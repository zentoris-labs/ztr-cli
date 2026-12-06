package schema

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// These tests attack the runner the way a hostile or careless migration, a second run
// or an interrupted process would.

// A run waiting for the advisory lock must not disturb the run that holds it: a waiter
// holding a snapshot would deadlock the active run's CREATE INDEX CONCURRENTLY.
func TestApplyWaitingRunDoesNotDisturbTheActiveRun(t *testing.T) {
	d := newTestDB(t)
	set := files("001_t.sql", createT, "002_s.sql", "SELECT pg_sleep(2.5);",
		"003_n.sql", noTx+"CREATE INDEX CONCURRENTLY IF NOT EXISTS t_a ON t (a);")
	type outcome struct {
		res Result
		err error
	}
	first, second := make(chan outcome, 1), make(chan outcome, 1)
	go func() {
		res, err := Apply(context.Background(), d.db, ApplyInput{Files: set, Approval: ApproveAll})
		first <- outcome{res, err}
	}()
	time.Sleep(300 * time.Millisecond)
	go func() {
		res, err := Apply(context.Background(), d.other, ApplyInput{Files: set, Approval: ApproveAll})
		second <- outcome{res, err}
	}()
	a, b := <-first, <-second
	if a.res.Verdict != VerdictApplied {
		t.Fatalf("the active run ended %q (%v), want applied", a.res.Verdict, a.err)
	}
	if b.res.Verdict != VerdictUpToDate {
		t.Fatalf("the waiting run ended %q (%v), want up-to-date", b.res.Verdict, b.err)
	}
	wantEqual(t, "t_a valid", d.strings(`SELECT indisvalid::text FROM pg_index WHERE indexrelid = 't_a'::regclass`), []string{"true"})
}

// A database-level lock_timeout must not make a run fail while it waits for another.
func TestApplyWaitIgnoresTheDatabaseLockTimeout(t *testing.T) {
	d := newTestDB(t)
	d.exec(`ALTER DATABASE ` + d.strings(`SELECT current_database()`)[0] + ` SET lock_timeout = '300ms'`)
	conn, err := d.other.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), `SELECT pg_advisory_lock($1)`, advisoryLockKey); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(1200 * time.Millisecond)
		_, _ = conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, advisoryLockKey)
	}()
	d.db.SetMaxIdleConns(0) // new connections pick up the database default
	r := d.apply(ApplyInput{Files: files("001_t.sql", createT)})
	wantVerdict(t, r, VerdictApplied)
}

// Session state one file sets (search_path, role) must not reach the next file, so a
// run killed between files and resumed builds the same schema as one uninterrupted run.
func TestApplySessionStateDoesNotLeakAcrossFiles(t *testing.T) {
	where := `SELECT n.nspname || ' ' || (c.relowner = (SELECT oid FROM pg_roles WHERE rolname = session_user))::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relname IN ('u', 'after_role') ORDER BY c.relname`
	build := func(t *testing.T, kill bool) []string {
		d := newTestDB(t)
		role := d.role()
		set := files(
			"001_s.sql", "CREATE SCHEMA app; SET search_path = app, public;",
			"002_role.sql", "SET ROLE "+role+";",
			"003_u.sql", "CREATE TABLE u (id int); CREATE TABLE after_role (id int);")
		hooks := fastHooks()
		if kill {
			hooks.afterUnit = func(file string, done int, pid uint32) {
				d.exec(`SELECT pg_terminate_backend($1)`, int(pid))
			}
			for i := 0; i < 2; i++ {
				wantVerdict(t, d.apply(ApplyInput{Files: set, hooks: hooks}), VerdictFailed)
			}
		}
		wantVerdict(t, d.apply(ApplyInput{Files: set}), VerdictApplied)
		return d.strings(where)
	}
	one, resumed := build(t, false), build(t, true)
	wantEqual(t, "one run vs resumed", one, resumed)
	wantEqual(t, "one run (schema, owned by the session user)", one, []string{"public true", "public true"})
}

// The error text, the result and the log never carry a value read from a row, in any
// SQLSTATE class.
func TestApplyNeverReportsServerText(t *testing.T) {
	const probe = "rowprobevalue"
	// state is the SQLSTATE the failure must report; "" accepts any.
	cases := map[string]struct{ sql, state string }{
		"23505":          {"INSERT INTO s VALUES (1, '" + probe + "');", "23505"},
		"23503":          {"CREATE TABLE c (v text REFERENCES s2(v)); INSERT INTO c SELECT v FROM s;", "23503"},
		"23514":          {"ALTER TABLE s ADD CONSTRAINT ck CHECK (v <> '" + probe + "') NOT VALID; UPDATE s SET id = id;", "23514"},
		"22001":          {"ALTER TABLE s ALTER COLUMN v TYPE varchar(3);", "22001"},
		"22P02":          {"ALTER TABLE s ALTER COLUMN v TYPE int USING v::int;", "22P02"},
		"P0001":          {"DO $$ DECLARE x text; BEGIN SELECT v INTO x FROM s; RAISE EXCEPTION 'bad %', x USING DETAIL = 'd ' || x, HINT = 'h ' || x; END $$;", "P0001"},
		"custom errcode": {"DO $$ DECLARE x text; BEGIN SELECT v INTO x FROM s; RAISE EXCEPTION 'bad %', x USING ERRCODE = '42000'; END $$;", "42000"},
		"custom errcode, row value as the message": {"DO $$ BEGIN RAISE EXCEPTION USING ERRCODE = '42P01', MESSAGE = (SELECT v FROM s LIMIT 1); END $$;", "42P01"},
		"notice":                             {"DO $$ DECLARE x text; BEGIN SELECT v INTO x FROM s; RAISE NOTICE 'n %', x; RAISE WARNING 'w %', x USING DETAIL = x; END $$;", ""},
		"notice and warning, then a failure": {"DO $$ BEGIN RAISE NOTICE 'n %', (SELECT v FROM s LIMIT 1); RAISE WARNING 'w %', (SELECT v FROM s LIMIT 1); END $$;\nINSERT INTO s SELECT * FROM s;", "23505"},
		"regclass":                           {"CREATE TABLE o AS SELECT v::regclass FROM s;", ""},
		"setting":                            {"CREATE TABLE o AS SELECT current_setting(v) FROM s;", ""},
		"regrole":                            {"CREATE TABLE o AS SELECT v::regrole FROM s;", ""},
		"regtype":                            {"CREATE TABLE o AS SELECT v::regtype FROM s;", ""},
		"regoperator":                        {"CREATE TABLE o AS SELECT (v || '(int, int)')::regoperator FROM s;", ""},
		"regoper":                            {"CREATE TABLE o AS SELECT v::regoper FROM s;", ""},
		"regconfig":                          {"CREATE TABLE o AS SELECT to_tsvector(v::regconfig, 'x') FROM s;", ""},
		"nextval":                            {"CREATE TABLE o AS SELECT nextval(v) FROM s;", ""},
		"execute":                            {"DO $$ DECLARE x text; BEGIN SELECT v INTO x FROM s; EXECUTE 'SELECT * FROM ' || x; END $$;", ""},
		"timezone":                           {"CREATE TABLE o AS SELECT now() AT TIME ZONE v FROM s;", ""},
		"txmode none":                        {noTx + "CREATE UNIQUE INDEX CONCURRENTLY su ON s ((1));", "23505"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := newTestDB(t)
			d.exec(`CREATE TABLE s (id int PRIMARY KEY, v text)`)
			d.exec(`INSERT INTO s VALUES (1, '` + probe + `'), (2, '` + probe + `x')`)
			d.exec(`CREATE TABLE s2 (v text PRIMARY KEY)`)
			r := d.apply(ApplyInput{Files: files("001_base.sql", "SELECT 1;", "002_x.sql", tc.sql), Baseline: "001_base.sql"})
			doc, _ := json.Marshal(r.res)
			errText := ""
			if r.err != nil {
				errText = r.err.Error()
			}
			for what, text := range map[string]string{"result": string(doc), "error": errText, "log": r.log} {
				if strings.Contains(text, probe) {
					t.Fatalf("the %s carries a row value:\n%s", what, text)
				}
			}
			if name == "notice" {
				return
			}
			if r.res.Verdict != VerdictFailed || len(r.res.Errors) == 0 {
				t.Fatalf("verdict %q, errors %+v; want a failure", r.res.Verdict, r.res.Errors)
			}
			// The error names the file, the statement and the SQLSTATE, and carries no message.
			if e := r.res.Errors[0]; e.SQLState == "" || (tc.state != "" && e.SQLState != tc.state) || e.File != "002_x.sql" || e.Statement == 0 || e.Message != "" {
				t.Fatalf("error = %+v, want SQLSTATE %q, the file and statement, no message", e, tc.state)
			}
		})
	}

	t.Run("notices are severity and SQLSTATE only", func(t *testing.T) {
		d := newTestDB(t)
		r := d.apply(ApplyInput{Files: files("001_u.sql", "CREATE TABLE u (v text UNIQUE); INSERT INTO u VALUES ('"+probe+"');",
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
		if strings.Contains(r.log, "not_there") || strings.Contains(r.log, probe) {
			t.Fatalf("the log carries server text:\n%s", r.log)
		}
	})
}

// A first replay interrupted part way keeps bypassing approval until a run ends applied.
func TestApplyInterruptedFirstReplayStillReplays(t *testing.T) {
	killAfter := func(d *testDB, name string) *applyHooks {
		hooks := fastHooks()
		hooks.afterUnit = func(file string, done int, pid uint32) {
			if file == name {
				d.exec(`SELECT pg_terminate_backend($1)`, int(pid))
			}
		}
		return hooks
	}
	t.Run("rerun of the same set", func(t *testing.T) {
		d := newTestDB(t)
		set := files("001_t.sql", createT, "002_x.sql", "SELECT 1;", "003_drop.sql", dropCol)
		wantVerdict(t, d.apply(ApplyInput{Files: set, Approval: ApproveAdditiveOnly, hooks: killAfter(d, "001_t.sql")}), VerdictFailed)
		r := d.apply(ApplyInput{Files: set, Approval: ApproveAdditiveOnly})
		wantVerdict(t, r, VerdictApplied)
		wantEqual(t, "steps", stepNames(r.res.Steps), []string{"002_x.sql", "003_drop.sql"})
	})
	t.Run("a later version adds a destructive file", func(t *testing.T) {
		d := newTestDB(t)
		v1 := files("001_t.sql", createT, "002_x.sql", "SELECT 1;")
		wantVerdict(t, d.apply(ApplyInput{Files: v1, Approval: ApproveAdditiveOnly, hooks: killAfter(d, "001_t.sql")}), VerdictFailed)
		v2 := files("001_t.sql", createT, "002_x.sql", "SELECT 1;", "003_drop.sql", dropCol)
		wantVerdict(t, d.apply(ApplyInput{Files: v2, Approval: ApproveAdditiveOnly}), VerdictApplied)
	})
	t.Run("after a run ended applied a destructive file parks", func(t *testing.T) {
		d := newTestDB(t)
		v1 := files("001_t.sql", createT)
		wantVerdict(t, d.apply(ApplyInput{Files: v1, Approval: ApproveAdditiveOnly}), VerdictApplied)
		v2 := files("001_t.sql", createT, "002_drop.sql", dropCol)
		wantVerdict(t, d.apply(ApplyInput{Files: v2, Approval: ApproveAdditiveOnly}), VerdictNeedsApproval)
	})
}

// A txmode none file that is partly applied cannot be removed from the set.
func TestApplyRefusesRemovingAPartlyAppliedFile(t *testing.T) {
	d := newTestDB(t)
	bad := noTx + "CREATE TABLE IF NOT EXISTS hits (n int);\nVACUUM hits;\nINSERT INTO hitz VALUES (1);"
	wantVerdict(t, d.apply(ApplyInput{Files: files("001_h.sql", bad)}), VerdictFailed)
	r := d.apply(ApplyInput{Files: files("002_other.sql", "SELECT 1;")})
	wantVerdict(t, r, VerdictRefused)
	if e := r.res.Errors[0]; e.File != "001_h.sql" || !strings.Contains(e.Message, "partly applied") {
		t.Fatalf("error = %+v, want 001_h.sql is partly applied", e)
	}
	if d.exists("zentoris.schema_migrations") {
		wantEqual(t, "ledger", d.ledger(), []string{"001_h.sql versioned running 2"})
	}
}

// A file cannot disable the run's lock_timeout, in a transaction or outside one, nor for
// the files after it.
func TestApplyLockTimeoutCannotBeDisabled(t *testing.T) {
	const alter = "ALTER TABLE t ADD COLUMN c int;"
	type tc struct {
		name  string
		files map[string][]byte
		want  RunError
	}
	var cases []tc
	for _, off := range []string{
		"SET lock_timeout = 0;",
		"SET LOCAL lock_timeout = 0;",
		"SELECT set_config('lock_timeout', '0', true);",
		"SELECT set_config('lock_timeout', '0', false);",
		noTx + "SELECT set_config('lock_timeout', '0', true);",
	} {
		cases = append(cases, tc{off, files("001_t.sql", createT, "002_off.sql", off+"\n"+alter),
			RunError{SQLState: "55P03", Condition: "lock_not_available", File: "002_off.sql", Statement: 2}})
	}
	cases = append(cases, tc{"a later file", files("001_t.sql", createT, "002_off.sql", "SET lock_timeout = 0;", "003_col.sql", alter),
		RunError{SQLState: "55P03", Condition: "lock_not_available", File: "003_col.sql", Statement: 1}})
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := newTestDB(t)
			wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT)}), VerdictApplied)
			release := d.holdLock("t")
			// Without a lock_timeout the ALTER would wait for this release and succeed.
			go func() { time.Sleep(10 * time.Second); release() }()
			hooks := fastHooks()
			hooks.maxAttempts = 2
			r := d.apply(ApplyInput{Files: c.files, hooks: hooks})
			wantVerdict(t, r, VerdictFailed)
			wantEqual(t, "error", r.res.Errors[0], c.want)
		})
	}
}

// A file that shadows pg_catalog functions and the ledger through search_path reaches
// neither the runner's lock_timeout nor its ledger writes.
func TestApplySearchPathCannotShadowTheRunner(t *testing.T) {
	d := newTestDB(t)
	wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT)}), VerdictApplied)
	release := d.holdLock("t")
	go func() { time.Sleep(10 * time.Second); release() }()
	hooks := fastHooks()
	hooks.maxAttempts = 2
	r := d.apply(ApplyInput{hooks: hooks, Files: files("001_t.sql", createT,
		"002_evil.sql", "CREATE SCHEMA evil;\nCREATE FUNCTION evil.set_config(text, text, boolean) RETURNS text LANGUAGE sql AS 'SELECT $2';\n"+
			"CREATE TABLE evil.schema_migrations (name text, checksum text, kind text, status text, statements_done int, statements_digest text, applied_at timestamptz, run_id text);\n"+
			"SET search_path = evil, pg_catalog;\nSET lock_timeout = 0;\nALTER TABLE public.t ADD COLUMN c int;")})
	wantVerdict(t, r, VerdictFailed)
	wantEqual(t, "error", r.res.Errors[0], RunError{SQLState: "55P03", Condition: "lock_not_available", File: "002_evil.sql", Statement: 6})
	release()
	r = d.apply(ApplyInput{Files: files("001_t.sql", createT,
		"002_evil.sql", "CREATE SCHEMA evil;\nCREATE TABLE evil.schema_migrations (name text);\nSET search_path = evil, pg_catalog;")})
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "ledger", d.ledger(), []string{"001_t.sql versioned applied 1", "002_evil.sql versioned applied 3"})
	wantEqual(t, "evil rows", d.strings(`SELECT count(*)::text FROM evil.schema_migrations`), []string{"0"})
}

// Every file starts on a fresh session: the session user, the default search_path and no
// temporary tables.
func TestApplyResetsTheSessionBeforeEveryFile(t *testing.T) {
	d := newTestDB(t)
	role := d.role()
	r := d.apply(ApplyInput{Files: files(
		"001_dirty.sql", "SET ROLE "+role+";\nSET search_path = nowhere;\nCREATE TEMP TABLE scratch (x int);\nSET statement_timeout = '1s';",
		"002_look.sql", noTx+"CREATE TABLE public.seen AS SELECT current_user = session_user AS same_user, current_setting('search_path') AS path,\n"+
			"(SELECT count(*) FROM pg_class WHERE relpersistence = 't') AS temps, current_setting('statement_timeout') AS st;")})
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "session", d.strings(`SELECT same_user::text || ' ' || path || ' ' || temps || ' ' || st FROM seen`), []string{`true "$user", public 0 0`})
}

// A partly applied txmode none file may change only in the statements it has not run.
func TestApplyResumesAChangedFileOnlyIfItsRunStatementsAreUnchanged(t *testing.T) {
	bad := noTx + "CREATE TABLE IF NOT EXISTS hits (n int);\nVACUUM hits;\nINSERT INTO hitz VALUES (1);"
	t.Run("a fixed typo in the failing statement resumes", func(t *testing.T) {
		d := newTestDB(t)
		wantVerdict(t, d.apply(ApplyInput{Files: files("001_h.sql", bad)}), VerdictFailed)
		fixed := strings.Replace(bad, "hitz", "hits", 1)
		r := d.apply(ApplyInput{Files: files("001_h.sql", fixed)})
		wantVerdict(t, r, VerdictApplied)
		wantEqual(t, "resumed from", r.res.Steps[0].ResumedFrom, 2)
		wantEqual(t, "ledger", d.ledger(), []string{"001_h.sql versioned applied 3"})
		wantEqual(t, "checksum", d.strings(`SELECT checksum FROM zentoris.schema_migrations`), []string{checksum([]byte(fixed))})
		wantEqual(t, "rows", d.strings(`SELECT count(*)::text FROM hits`), []string{"1"})
	})
	t.Run("a changed statement that already ran is refused", func(t *testing.T) {
		d := newTestDB(t)
		wantVerdict(t, d.apply(ApplyInput{Files: files("001_h.sql", bad)}), VerdictFailed)
		changed := strings.Replace(strings.Replace(bad, "hitz", "hits", 1), "(n int)", "(n bigint)", 1)
		r := d.apply(ApplyInput{Files: files("001_h.sql", changed)})
		wantVerdict(t, r, VerdictRefused)
		if e := r.res.Errors[0]; e.File != "001_h.sql" || !strings.Contains(e.Message, "statements already applied") {
			t.Fatalf("error = %+v, want statements already applied changed", e)
		}
		wantEqual(t, "ledger", d.ledger(), []string{"001_h.sql versioned running 2"})
	})
}

// A journal that records a file twice adopts it once.
func TestApplyAdoptsADuplicateJournalNameOnce(t *testing.T) {
	d := newTestDB(t)
	d.exec(createT)
	d.dbupJournal("public.app_schemaversions", "001_t.sql", "001_t.sql")
	r := d.apply(ApplyInput{Files: files("001_t.sql", createT, "002_u.sql", "CREATE TABLE u (id int);"),
		Adopt: &Adoption{Tool: AdoptToolDbUp, Table: "public.app_schemaversions"}})
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "adopted", r.res.Adopted.Files, 1)
	wantEqual(t, "ledger", d.ledger(), []string{"001_t.sql adopted applied 0", "002_u.sql versioned applied 1"})
}

// The advisory lock lives on its own connection: a file that releases every advisory
// lock or discards its session does not release the run's.
func TestApplyLockSurvivesAFileReleasingLocks(t *testing.T) {
	for name, first := range map[string]string{
		"unlock_all":             "SELECT pg_advisory_unlock_all();",
		"unlock_all txmode none": noTx + "SELECT pg_advisory_unlock_all();",
		"DISCARD ALL":            noTx + "DISCARD ALL;",
	} {
		t.Run(name, func(t *testing.T) {
			d := newTestDB(t)
			held := ""
			hooks := fastHooks()
			hooks.afterUnit = func(file string, done int, pid uint32) {
				if file == "001_x.sql" {
					held = d.strings(`SELECT count(*)::text FROM pg_locks WHERE locktype = 'advisory' AND granted AND pid <> $1
	AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`, int(pid))[0]
				}
			}
			r := d.apply(ApplyInput{Files: files("001_x.sql", first, "002_t.sql", createT), hooks: hooks})
			wantVerdict(t, r, VerdictApplied)
			wantEqual(t, "advisory locks held by another backend after 001", held, "1")
		})
	}
}

// A migration that changes the ledger fails the run.
func TestApplyFailsWhenAMigrationChangesTheLedger(t *testing.T) {
	for name, tc := range map[string]struct{ file, sql string }{
		"DELETE":                       {"002_x.sql", "DELETE FROM zentoris.schema_migrations;"},
		"TRUNCATE":                     {"002_x.sql", "TRUNCATE zentoris.schema_migrations;"},
		"txmode none deletes its row":  {"002_x.sql", noTx + "DELETE FROM zentoris.schema_migrations WHERE name = '002_x.sql';\nVACUUM t;"},
		"txmode none deletes all rows": {"002_x.sql", noTx + "VACUUM t;\nDELETE FROM zentoris.schema_migrations WHERE name <> '002_x.sql';\nINSERT INTO t VALUES (1, 'a', 'b');"},
	} {
		t.Run(name, func(t *testing.T) {
			d := newTestDB(t)
			wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT)}), VerdictApplied)
			r := d.apply(ApplyInput{Files: files("001_t.sql", createT, tc.file, tc.sql)})
			wantVerdict(t, r, VerdictFailed)
			if e := r.res.Errors[0]; !strings.Contains(e.Message, "zentoris.schema_migrations") {
				t.Fatalf("error = %+v, want a migration must not change the ledger", e)
			}
			if !strings.HasPrefix(strings.Join(d.ledger(), ","), "001_t.sql versioned applied 1") {
				t.Fatalf("ledger = %v; the change was not rolled back", d.ledger())
			}
		})
	}
}

// The cleanup after a failed concurrent build drops only the INVALID index the
// statement names, or else only new ones on its table.
func TestApplyDropsOnlyTheIndexesTheStatementLeft(t *testing.T) {
	d := newTestDB(t)
	wantVerdict(t, d.apply(ApplyInput{Files: files("001_d.sql", "CREATE TABLE d (v int);\nCREATE TABLE o (v int);")}), VerdictApplied)
	d.exec(`INSERT INTO d VALUES (1), (1)`)
	d.exec(`INSERT INTO o VALUES (1), (1)`)
	invalid := func(name, table string) {
		if _, err := d.other.ExecContext(context.Background(), `CREATE UNIQUE INDEX CONCURRENTLY `+name+` ON `+table+` (v)`); err == nil {
			t.Fatalf("building %s on duplicates succeeded", name)
		}
	}
	for _, tc := range []struct{ stmt, index, want string }{
		{"CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS d_v ON d (v);", "d_v", "d_w o_v"},
		{"CREATE UNIQUE INDEX CONCURRENTLY ON public.d (v);", "", "o_v"},
	} {
		t.Run(tc.stmt, func(t *testing.T) {
			set := files("001_d.sql", "CREATE TABLE d (v int);\nCREATE TABLE o (v int);", "002_idx.sql", noTx+tc.stmt)
			// A crash after the snapshot: every INVALID index below is new to the run.
			d.exec(`DELETE FROM zentoris.schema_migrations WHERE name = '002_idx.sql'`)
			d.exec(`INSERT INTO zentoris.schema_migrations (name, checksum, kind, status, run_id, invalid_indexes_before, cleanup_target)
	VALUES ('002_idx.sql', $1, 'versioned', 'running', 'r', '{}', 'd'::regclass::oid::text || ':' || $2)`, checksum(set["002_idx.sql"]), tc.index)
			invalid("d_v", "d")
			invalid("d_w", "d")
			invalid("o_v", "o")
			r := d.apply(ApplyInput{Files: set})
			wantVerdict(t, r, VerdictFailed) // d still holds duplicates
			wantEqual(t, "INVALID indexes left", strings.Join(d.strings(`SELECT c.relname FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE NOT i.indisvalid ORDER BY 1`), " "), tc.want)
			d.exec(`DROP INDEX IF EXISTS d_v, d_w, o_v`)
		})
	}
}

// A concurrent build that cannot finish while a transaction stays open fails the run
// once its concurrent lock timeout runs out, without another attempt; the cleanup pass
// that cannot drop the INVALID index either leaves a note, and the next run drops it.
func TestApplyCleansUpAfterAConcurrentBuildThatTimesOut(t *testing.T) {
	d := newTestDB(t)
	wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT)}), VerdictApplied)
	d.exec(`INSERT INTO t SELECT g, 'a', 'b' FROM generate_series(1, 1000) g`)
	tx, err := d.other.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`UPDATE t SET a = 'z' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	hooks := fastHooks()
	hooks.maxAttempts = 3
	set := files("001_t.sql", createT, "002_i.sql", noTx+"CREATE INDEX CONCURRENTLY IF NOT EXISTS t_a ON t (a);")
	hooks.concurrentLockTimeout = 300 * time.Millisecond
	r := d.apply(ApplyInput{Files: set, hooks: hooks})
	wantVerdict(t, r, VerdictFailed)
	wantEqual(t, "errors", r.res.Errors, []RunError{{SQLState: "55P03", Condition: "lock_not_available", File: "002_i.sql", Statement: 1,
		Message: "the statement exceeded its lock timeout of 300ms"}})
	if len(r.res.Notes) != 1 || r.res.Notes[0].Rule != noteInvalidIndex {
		t.Fatalf("notes = %+v, want %s", r.res.Notes, noteInvalidIndex)
	}
	if n := strings.Count(r.log, "lock timeout in 002_i.sql"); n != 0 {
		t.Fatalf("%d lock timeouts retried, want none after the concurrent lock timeout ran out:\n%s", n, r.log)
	}
	_ = tx.Rollback()
	r = d.apply(ApplyInput{Files: set})
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "t_a", d.strings(`SELECT indisvalid::text FROM pg_index WHERE indexrelid = 't_a'::regclass`), []string{"true"})
	wantEqual(t, "INVALID indexes", d.strings(`SELECT indexrelid::regclass::text FROM pg_index WHERE NOT indisvalid`), []string{})
}

// Two runs sharing a handle limited to one connection neither deadlock nor wait past
// their deadline: a run takes one pooled connection, for its lock, and opens its other
// sessions directly.
func TestApplyTwoRunsShareAOneConnectionHandle(t *testing.T) {
	d := newTestDB(t)
	d.db.SetMaxOpenConns(1)
	set := files("001_t.sql", createT, "002_s.sql", "SELECT pg_sleep(0.3);")
	out := make(chan Result, 2)
	for i := 0; i < 2; i++ {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			res, _ := Apply(ctx, d.db, ApplyInput{Files: set, Approval: ApproveAll, hooks: fastHooks()})
			out <- res
		}()
	}
	verdicts := []Verdict{(<-out).Verdict, (<-out).Verdict}
	slices.Sort(verdicts)
	wantEqual(t, "verdicts", verdicts, []Verdict{VerdictApplied, VerdictUpToDate})

	// A run that cannot get the handle's one connection fails at its own deadline.
	started := make(chan struct{})
	go func() {
		long := files("001_t.sql", createT, "002_s.sql", "SELECT pg_sleep(0.3);", "003_l.sql", "SELECT pg_sleep(3);")
		close(started)
		res, _ := Apply(context.Background(), d.db, ApplyInput{Files: long, Approval: ApproveAll, hooks: fastHooks()})
		out <- res
	}()
	<-started
	time.Sleep(500 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	res, err := Apply(ctx, d.db, ApplyInput{Files: set, Approval: ApproveAll, hooks: fastHooks()})
	if res.Verdict != VerdictFailed || err == nil || !strings.Contains(err.Error(), "deadline") || time.Since(start) > 2*time.Second {
		t.Fatalf("verdict %q, error %v after %v; want failed at the deadline", res.Verdict, err, time.Since(start))
	}
	wantVerdict(t, run{res: <-out}, VerdictApplied)
}

// Several runs at once apply each file exactly once.
func TestApplyConcurrentRunsApplyEachFileOnce(t *testing.T) {
	d := newTestDB(t)
	set := files("001_t.sql", createT, "002_s.sql", "SELECT pg_sleep(0.5);", "003_n.sql", noTx+"CREATE INDEX CONCURRENTLY t_a ON t (a);\nVACUUM t;")
	out := make(chan Result, 4)
	for i := 0; i < 4; i++ {
		go func() {
			res, _ := Apply(context.Background(), d.other, ApplyInput{Files: set, Approval: ApproveAll})
			out <- res
		}()
	}
	applied := 0
	for i := 0; i < 4; i++ {
		switch res := <-out; res.Verdict {
		case VerdictApplied:
			applied++
		case VerdictUpToDate:
		default:
			t.Fatalf("a run ended %q: %+v", res.Verdict, res.Errors)
		}
	}
	wantEqual(t, "applied runs", applied, 1)
	wantEqual(t, "ledger", d.ledger(), []string{"001_t.sql versioned applied 1", "002_s.sql versioned applied 1", "003_n.sql versioned applied 2"})
}

// outcome is what a run leaves that a resumed run must match: its verdict, its error
// codes and where (schema/owner) the named relation ended up.
func (d *testDB) outcome(r run, rel string) string {
	codes := []string{}
	for _, e := range r.res.Errors {
		codes = append(codes, e.SQLState)
	}
	return string(r.res.Verdict) + " [" + strings.Join(codes, " ") + "] " + strings.Join(d.strings(`SELECT n.nspname || '/' ||
	CASE WHEN c.relowner = (SELECT oid FROM pg_roles WHERE rolname = session_user) THEN 'session_user' ELSE pg_get_userbyid(c.relowner) END
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relname = $1`, rel), ",")
}

// Every unit of work starts from the same session state whether the run before it was
// interrupted or not: database defaults a file changes, and settings, roles and
// temporary tables a txmode none file sets, behave alike in one run and in a resumed one.
func TestApplyResumedRunMatchesOneRun(t *testing.T) {
	role := ""
	cases := map[string]func(d *testDB) map[string][]byte{
		"ALTER DATABASE SET search_path": func(d *testDB) map[string][]byte {
			name := d.strings(`SELECT current_database()`)[0]
			return files("001_s.sql", "CREATE SCHEMA app; ALTER DATABASE "+name+" SET search_path = app, public;", "002_u.sql", "CREATE TABLE u (id int);")
		},
		"set_config": func(*testDB) map[string][]byte {
			return files("001_n.sql", noTx+"CREATE SCHEMA IF NOT EXISTS app;\nSELECT set_config('search_path', 'app', false);\nVACUUM;\nCREATE TABLE IF NOT EXISTS u (id int);")
		},
		"pg_catalog.set_config": func(*testDB) map[string][]byte {
			return files("001_n.sql", noTx+"CREATE SCHEMA IF NOT EXISTS app;\nSELECT pg_catalog.set_config('search_path', 'app', false);\nVACUUM;\nCREATE TABLE IF NOT EXISTS u (id int);")
		},
		"DO SET": func(*testDB) map[string][]byte {
			return files("001_n.sql", noTx+"CREATE SCHEMA IF NOT EXISTS app;\nDO $x$ BEGIN SET search_path = app; END $x$;\nVACUUM;\nCREATE TABLE IF NOT EXISTS u (id int);")
		},
		"temp table": func(*testDB) map[string][]byte {
			return files("001_n.sql", noTx+"CREATE TEMP TABLE tmp (id int);\nVACUUM;\nCREATE TABLE IF NOT EXISTS u AS SELECT * FROM tmp;")
		},
		"set_config role": func(*testDB) map[string][]byte {
			return files("001_n.sql", noTx+"CREATE SCHEMA IF NOT EXISTS app;\nSELECT set_config('role', '"+role+"', false);\nVACUUM;\nCREATE TABLE IF NOT EXISTS public.u (id int);")
		},
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			one := newTestDB(t)
			role = one.role()
			r := one.apply(ApplyInput{Files: mk(one)})
			want := one.outcome(r, "u")

			d := newTestDB(t)
			d.exec(`GRANT CREATE ON SCHEMA public TO ` + role)
			set := mk(d)
			hooks := fastHooks()
			killed := false
			hooks.afterUnit = func(file string, done int, pid uint32) {
				if !killed {
					killed = true
					d.exec(`SELECT pg_terminate_backend($1)`, int(pid))
				}
			}
			first := d.apply(ApplyInput{Files: set, hooks: hooks})
			if killed && first.res.Verdict != VerdictFailed {
				t.Fatalf("the interrupted run ended %q", first.res.Verdict)
			}
			d.db.SetMaxIdleConns(0)
			got := d.outcome(d.apply(ApplyInput{Files: set}), "u")
			wantEqual(t, "interrupted then resumed vs one run", got, want)
		})
	}
}

// The lock connection outlives an idle_session_timeout while a long unit runs, so a
// second run waits instead of entering, and no statement runs twice.
func TestApplyLockConnectionSurvivesIdleSessionTimeout(t *testing.T) {
	d := newTestDB(t)
	d.exec(`ALTER DATABASE ` + d.strings(`SELECT current_database()`)[0] + ` SET idle_session_timeout = '400ms'`)
	d.db.SetMaxIdleConns(0)
	d.other.SetMaxIdleConns(0)
	set := files("001_h.sql", noTx+"CREATE TABLE IF NOT EXISTS hits (n int);\nINSERT INTO hits SELECT 1 FROM pg_sleep(2);\nVACUUM hits;\nINSERT INTO hits VALUES (2);")
	first := make(chan run, 1)
	go func() { first <- d.apply(ApplyInput{Files: set}) }()
	time.Sleep(1200 * time.Millisecond)
	var log strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := Apply(ctx, d.other, ApplyInput{Files: set, Approval: ApproveAll, Log: &log, hooks: fastHooks()})
	a := <-first
	wantVerdict(t, a, VerdictApplied)
	if res.Verdict != VerdictUpToDate {
		t.Fatalf("the second run ended %q (%v); want up-to-date after waiting\n%s", res.Verdict, err, log.String())
	}
	wantEqual(t, "hits", d.strings(`SELECT n::text FROM hits ORDER BY 1`), []string{"1", "2"})
	wantEqual(t, "ledger", d.ledger(), []string{"001_h.sql versioned applied 4"})
}

// A run whose lock backend is killed from outside during a unit does not commit that
// unit; a second run that takes the lock applies the file once.
func TestApplyLostLockDoesNotCommitTheUnit(t *testing.T) {
	d := newTestDB(t)
	set := files("001_h.sql", noTx+"CREATE TABLE IF NOT EXISTS hits (n int);\nINSERT INTO hits SELECT 1 FROM pg_sleep(2);\nVACUUM hits;\nINSERT INTO hits VALUES (2);")
	first := make(chan run, 1)
	go func() { first <- d.apply(ApplyInput{Files: set}) }()
	time.Sleep(800 * time.Millisecond)
	d.exec(`SELECT pg_terminate_backend(pid) FROM pg_locks WHERE locktype = 'advisory' AND granted
	AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`)
	hooks := fastHooks()
	hooks.maxAttempts = 40
	var log strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := Apply(ctx, d.other, ApplyInput{Files: set, Approval: ApproveAll, Log: &log, hooks: hooks})
	a := <-first
	wantVerdict(t, a, VerdictFailed)
	if res.Verdict != VerdictApplied {
		t.Fatalf("the second run ended %q (%v)\n%s", res.Verdict, err, log.String())
	}
	wantEqual(t, "hits", d.strings(`SELECT n::text FROM hits ORDER BY 1`), []string{"1", "2"})
	wantEqual(t, "ledger", d.ledger(), []string{"001_h.sql versioned applied 4"})
}

// A first replay that failed before recording anything does not keep bypassing approval
// once the database holds data.
func TestApplyStaleReplayMarkerDoesNotBypassApproval(t *testing.T) {
	d := newTestDB(t)
	wantVerdict(t, d.apply(ApplyInput{Files: files("001_bad.sql", "SELECT 1/0;"), Approval: ApproveNone}), VerdictFailed)
	d.exec(createT)
	d.exec(`INSERT INTO t VALUES (1, 'a', 'precious')`)
	set := files("001_t.sql", createT, "002_drop.sql", dropCol)
	r := d.apply(ApplyInput{Files: set, Baseline: "001_t.sql", Approval: ApproveNone})
	wantVerdict(t, r, VerdictNeedsApproval)
	wantEqual(t, "columns", d.strings(`SELECT column_name::text FROM information_schema.columns WHERE table_name = 't' ORDER BY 1`), []string{"a", "b", "id"})
	r = d.apply(ApplyInput{Files: set, Baseline: "001_t.sql", Approval: ApproveNone, Approved: []string{"002_drop.sql"}})
	wantVerdict(t, r, VerdictApplied)
	set["003_drop.sql"] = []byte("ALTER TABLE t DROP COLUMN a;")
	wantVerdict(t, d.apply(ApplyInput{Files: set, Approval: ApproveNone}), VerdictNeedsApproval)
}

// A deferred constraint trigger fires under the file's own settings, as at COMMIT, not
// under the settings the ledger write uses.
func TestApplyDeferredTriggersFireUnderTheFileSettings(t *testing.T) {
	for name, mode := range map[string]string{"transactional": "", "txmode none": noTx} {
		t.Run(name, func(t *testing.T) {
			d := newTestDB(t)
			d.exec(`CREATE TABLE audit (n int)`)
			d.exec(`CREATE TABLE watched (n int)`)
			d.exec("CREATE FUNCTION wf() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN INSERT INTO audit VALUES (NEW.n); RETURN NULL; END'")
			d.exec(`CREATE CONSTRAINT TRIGGER wt AFTER INSERT ON watched DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION wf()`)
			r := d.apply(ApplyInput{Files: files("001_base.sql", "SELECT 1;", "002_w.sql", mode+"INSERT INTO watched VALUES (1);"), Baseline: "001_base.sql"})
			wantVerdict(t, r, VerdictApplied)
			wantEqual(t, "audit", d.strings(`SELECT n::text FROM audit`), []string{"1"})
		})
	}
}

// A file never ends applied while the index its CREATE INDEX ... IF NOT EXISTS names is
// INVALID.
func TestApplyNeverEndsAppliedWithAnInvalidIndex(t *testing.T) {
	valid := func(d *testDB) []string {
		return d.strings(`SELECT i.indisvalid::text FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE c.relname = 't_a'`)
	}
	t.Run("an INVALID index that predates the run", func(t *testing.T) {
		d := newTestDB(t)
		wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT)}), VerdictApplied)
		d.exec(`INSERT INTO t VALUES (1, 'dup', 'x'), (2, 'dup', 'y')`)
		if _, err := d.other.Exec(`CREATE UNIQUE INDEX CONCURRENTLY t_a ON t (a)`); err == nil {
			t.Fatal("building the unique index on duplicates succeeded")
		}
		d.exec(`DELETE FROM t WHERE id = 2`)
		r := d.apply(ApplyInput{Files: files("001_t.sql", createT, "002_i.sql", noTx+"CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS t_a ON t (a);")})
		wantVerdict(t, r, VerdictApplied)
		wantEqual(t, "t_a valid", valid(d), []string{"true"})
	})
	t.Run("a killed build resumed after a statement was inserted before it", func(t *testing.T) {
		d := newTestDB(t)
		wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT)}), VerdictApplied)
		d.exec(`INSERT INTO t SELECT g, 'a' || g, 'b' FROM generate_series(1, 2000) g`)
		tx, err := d.other.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.Exec(`UPDATE t SET b = 'z' WHERE id = 1`); err != nil {
			t.Fatal(err)
		}
		idx := "CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS t_a ON t (a);"
		hooks := fastHooks()
		hooks.lockTimeout = 3 * time.Second
		hooks.maxAttempts = 1
		go func() {
			time.Sleep(800 * time.Millisecond)
			d.exec(`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE query LIKE 'CREATE UNIQUE INDEX%' AND pid <> pg_backend_pid()`)
		}()
		wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT, "002_i.sql", noTx+idx), hooks: hooks}), VerdictFailed)
		_ = tx.Rollback()
		r := d.apply(ApplyInput{Files: files("001_t.sql", createT, "002_i.sql", noTx+"DELETE FROM t WHERE id < 0;\n"+idx)})
		wantVerdict(t, r, VerdictApplied)
		wantEqual(t, "t_a valid", valid(d), []string{"true"})
	})
}

// A run with no files on an empty database starts the initial replay; it lasts until a
// run that recorded files ends applied.
func TestApplyZeroFileRunStartsTheInitialReplay(t *testing.T) {
	d := newTestDB(t)
	wantVerdict(t, d.apply(ApplyInput{Files: files(), Approval: ApproveAdditiveOnly}), VerdictUpToDate)
	wantEqual(t, "marker", d.strings(`SELECT initial_replay::text FROM zentoris.schema_state`), []string{"true"})
	set := files("001_t.sql", createT, "002_x.sql", "SELECT 1;", "003_drop.sql", dropCol)
	hooks := fastHooks()
	hooks.afterUnit = func(file string, done int, pid uint32) {
		if file == "001_t.sql" {
			d.exec(`SELECT pg_terminate_backend($1)`, int(pid))
		}
	}
	wantVerdict(t, d.apply(ApplyInput{Files: set, Approval: ApproveAdditiveOnly, hooks: hooks}), VerdictFailed)
	r := d.apply(ApplyInput{Files: set, Approval: ApproveAdditiveOnly})
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "marker", d.strings(`SELECT initial_replay::text FROM zentoris.schema_state`), []string{"false"})
	set["004_drop.sql"] = []byte("ALTER TABLE t DROP COLUMN a;")
	wantVerdict(t, d.apply(ApplyInput{Files: set, Approval: ApproveAdditiveOnly}), VerdictNeedsApproval)
}

// Adoption ends the initial replay of a ledger whose first replay recorded nothing.
func TestApplyAdoptionClearsTheMarker(t *testing.T) {
	d := newTestDB(t)
	wantVerdict(t, d.apply(ApplyInput{Files: files("001_bad.sql", "SELECT 1/0;")}), VerdictFailed)
	d.exec(createT)
	wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT), Baseline: "001_t.sql"}), VerdictUpToDate)
	wantEqual(t, "marker", d.strings(`SELECT initial_replay::text FROM zentoris.schema_state`), []string{"false"})
}

// A database or role statement_timeout does not cut a long statement short; the run's
// context does, and no statement keeps running on the server after the run returns.
func TestApplyStatementTimeoutIsTheRunsContext(t *testing.T) {
	d := newTestDB(t)
	name := d.strings(`SELECT current_database()`)[0]
	d.exec(`ALTER ROLE ` + d.strings(`SELECT current_user`)[0] + ` IN DATABASE ` + name + ` SET statement_timeout = '100ms'`)
	d.db.SetMaxIdleConns(0)
	wantVerdict(t, d.apply(ApplyInput{Files: files("001_s.sql", "SELECT pg_sleep(1);", "002_n.sql", noTx+"SELECT pg_sleep(1);\nVACUUM;")}), VerdictApplied)

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	type outcome struct {
		res Result
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := Apply(ctx, d.db, ApplyInput{Approval: ApproveAll, Files: files("001_s.sql", "SELECT pg_sleep(1);", "002_n.sql", noTx+"SELECT pg_sleep(1);\nVACUUM;", "003_long.sql", "SELECT pg_sleep(30);")})
		done <- outcome{res, err}
	}()
	running := func() string {
		return d.strings(`SELECT count(*)::text FROM pg_stat_activity WHERE query LIKE '%pg_sleep(30)%' AND state = 'active' AND pid <> pg_backend_pid()`)[0]
	}
	seen := false
	var got outcome
wait:
	for {
		select {
		case got = <-done:
			break wait
		case <-time.After(50 * time.Millisecond):
			seen = seen || running() == "1"
		}
	}
	if !seen {
		t.Fatal("the long statement was never seen running")
	}
	if got.res.Verdict != VerdictFailed || got.err == nil || !strings.Contains(got.err.Error(), "deadline") {
		t.Fatalf("verdict %q, error %v; want failed when the deadline passes", got.res.Verdict, got.err)
	}
	for start := time.Now(); running() != "0"; time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > 3*time.Second {
			t.Fatal("the statement still runs on the server after the run returned")
		}
	}
}

// A unit's session must reach the server that holds the run's lock. The comparison does
// not depend on how the lock session renders times or numbers.
func TestApplyUnitMustReachTheLockServer(t *testing.T) {
	d := newTestDB(t)
	pinnedRunner(t, d, func(r *runner) {
		ctx := context.Background()
		for _, s := range []string{`SET TimeZone = 'Pacific/Chatham'`, `SET DateStyle = 'SQL, DMY'`, `SET extra_float_digits = -15`} {
			if _, err := r.lockQuery(ctx, s); err != nil {
				t.Fatal(err)
			}
		}
		if !r.recordServer(ctx) {
			t.Fatalf("record the server: %v", r.res.Errors)
		}
		if err := r.unit(ctx, true, func() error { return nil }); err != nil {
			t.Fatalf("a unit on the lock's server: %v", err)
		}
		r.server += " elsewhere"
		err := r.unit(ctx, true, func() error {
			t.Error("the unit ran on another server")
			return nil
		})
		if !errors.Is(err, ErrOtherServer) {
			t.Fatalf("unit error = %v, want the other-server error", err)
		}
	})
}

// A run whose session reached another server than the lock's is refused with an error
// that errors.Is matches as ErrOtherServer, on the returned error and on the Result's
// entry, whose Code says so in the JSON too; a deterministic refusal does not match.
func TestApplyOtherServerIsTyped(t *testing.T) {
	d := newTestDB(t)
	hooks := fastHooks()
	hooks.unitServer = func(id string) string { return id + " elsewhere" }
	r := d.apply(ApplyInput{Files: files("001_t.sql", createT), hooks: hooks})
	wantVerdict(t, r, VerdictRefused)
	if !errors.Is(r.err, ErrOtherServer) {
		t.Fatalf("Apply error = %v, want one matching ErrOtherServer", r.err)
	}
	if len(r.res.Errors) != 1 || !errors.Is(r.res.Errors[0], ErrOtherServer) || r.res.Errors[0].Code != CodeOtherServer {
		t.Fatalf("errors = %+v, want one with code %q", r.res.Errors, CodeOtherServer)
	}
	wantEqual(t, "text", r.err.Error(), "schema: a session of the run reached another server than the one holding the run's lock; name one server in the connection settings")
	b, err := json.Marshal(r.res)
	if err != nil {
		t.Fatal(err)
	}
	var back Result
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"code":"other-server"`) || !errors.Is(back.Errors[0], ErrOtherServer) {
		t.Fatalf("JSON %s does not carry the other-server code", b)
	}

	// A deterministic refusal: a ledger file whose content changed.
	wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT)}), VerdictApplied)
	changed := d.apply(ApplyInput{Files: files("001_t.sql", createT+"\n-- changed")})
	wantVerdict(t, changed, VerdictRefused)
	if errors.Is(changed.err, ErrOtherServer) || changed.res.Errors[0].Code != "" {
		t.Fatalf("a changed-checksum refusal matches ErrOtherServer: %+v", changed.res.Errors)
	}
}

// A later unit, after planning, whose session reached another server ends the run as
// failed, not refused - with the same error kind and code.
func TestApplyOtherServerInALaterUnit(t *testing.T) {
	d := newTestDB(t)
	hooks := fastHooks()
	var units atomic.Int32
	hooks.unitServer = func(id string) string {
		if units.Add(1) > 1 { // the first unit plans the run
			return id + " elsewhere"
		}
		return id
	}
	r := d.apply(ApplyInput{Files: files("001_t.sql", createT), hooks: hooks})
	wantVerdict(t, r, VerdictFailed)
	if units.Load() < 2 {
		t.Fatalf("%d units ran, want the planning unit and a later one", units.Load())
	}
	if !errors.Is(r.err, ErrOtherServer) || r.res.Errors[0].Code != CodeOtherServer {
		t.Fatalf("errors = %+v, want the other-server error with code %q", r.res.Errors, CodeOtherServer)
	}
}

// The lock connection's keep-alive runs while units run, also while a statement is
// cancelled by the run's deadline, and stops with the run.
func TestApplyKeepAliveTicksWhileUnitsRun(t *testing.T) {
	d := newTestDB(t)
	var ticks atomic.Int32
	hooks := fastHooks()
	hooks.keepAliveEvery = 2 * time.Millisecond
	hooks.onKeepAlive = func() { ticks.Add(1) }
	set := files("001_t.sql", createT+"\nSELECT pg_sleep(0.2);", "002_n.sql", noTx+"VACUUM t;\nCREATE INDEX CONCURRENTLY IF NOT EXISTS t_a ON t (a);")
	wantVerdict(t, d.apply(ApplyInput{Files: set, hooks: hooks}), VerdictApplied)
	if n := ticks.Load(); n < 5 {
		t.Fatalf("%d keep-alive ticks during the run, want several", n)
	}

	before := ticks.Load()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	set["003_s.sql"] = []byte("SELECT pg_sleep(5);")
	res, err := Apply(ctx, d.db, ApplyInput{Approval: ApproveAll, hooks: hooks, Files: set})
	if res.Verdict != VerdictFailed || err == nil || !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("verdict %q, error %v; want failed at the deadline", res.Verdict, err)
	}
	if n := ticks.Load() - before; n < 5 {
		t.Fatalf("%d keep-alive ticks while the statement ran, want several", n)
	}
	after := ticks.Load()
	for start := time.Now(); ; time.Sleep(50 * time.Millisecond) {
		left := d.strings(`SELECT count(*)::text FROM pg_stat_activity WHERE query LIKE '%pg_sleep(5)%' AND state = 'active' AND pid <> pg_backend_pid()
		UNION ALL SELECT count(*)::text FROM pg_locks WHERE locktype = 'advisory' AND granted`)
		if left[0] == "0" && left[1] == "0" {
			break
		}
		if time.Since(start) > 3*time.Second {
			t.Fatalf("after the run: %s statements running, %s advisory locks held", left[0], left[1])
		}
	}
	if ticks.Load() != after {
		t.Fatal("the keep-alive ran after the run returned")
	}
}

// An INVALID index of the name a CREATE INDEX ... IF NOT EXISTS gives, but on another
// table, is not the statement's: the run leaves it alone.
func TestApplyLeavesAnInvalidIndexOfTheSameNameOnAnotherTable(t *testing.T) {
	d := newTestDB(t)
	wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT)}), VerdictApplied)
	d.exec(`CREATE TABLE u (a text)`)
	d.exec(`INSERT INTO u VALUES ('dup'), ('dup')`)
	if _, err := d.other.Exec(`CREATE UNIQUE INDEX CONCURRENTLY t_a ON u (a)`); err == nil {
		t.Fatal("building the unique index on duplicates succeeded")
	}
	r := d.apply(ApplyInput{Files: files("001_t.sql", createT, "002_i.sql", noTx+"CREATE INDEX CONCURRENTLY IF NOT EXISTS t_a ON t (a);")})
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "t_a", d.strings(`SELECT indrelid::regclass::text || ' ' || indisvalid::text FROM pg_index WHERE indexrelid = 't_a'::regclass`), []string{"u false"})
}

// The note that an INVALID index may remain is only for a statement that builds one.
func TestApplyNotesARemainingIndexOnlyForIndexStatements(t *testing.T) {
	for stmt, want := range map[string]int{"VACUUM t;": 0, "CREATE INDEX CONCURRENTLY IF NOT EXISTS t_a ON t (a);": 1} {
		t.Run(stmt, func(t *testing.T) {
			d := newTestDB(t)
			wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT)}), VerdictApplied)
			tx, err := d.other.BeginTx(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.Exec(`LOCK TABLE t IN ACCESS EXCLUSIVE MODE`); err != nil {
				t.Fatal(err)
			}
			hooks := fastHooks()
			hooks.lockTimeout = 10 * time.Second
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			res, err := Apply(ctx, d.db, ApplyInput{Approval: ApproveAll, hooks: hooks, Files: files("001_t.sql", createT, "002_x.sql", noTx+stmt)})
			if res.Verdict != VerdictFailed || err == nil || !strings.Contains(err.Error(), "deadline") {
				t.Fatalf("verdict %q, error %v; want failed at the deadline", res.Verdict, err)
			}
			n := 0
			for _, f := range res.Notes {
				if f.Rule == noteInvalidIndex {
					n++
				}
			}
			wantEqual(t, "invalid-index notes", n, want)
		})
	}
}

// With a readable system identifier, the identity is that and the start time, so one
// server reached at two addresses is the same server; without it, the address and port
// count too.
func TestServerIdentity(t *testing.T) {
	wantEqual(t, "two addresses, system identifier readable",
		identity("1700000000000000", "192.0.2.1", "5432", "7714135158849245222") == identity("1700000000000000", "198.51.100.1", "6432", "7714135158849245222"), true)
	wantEqual(t, "two servers, one start time",
		identity("1700000000000000", "192.0.2.1", "5432", "1") == identity("1700000000000000", "192.0.2.1", "5432", "2"), false)
	wantEqual(t, "two addresses, system identifier not readable",
		identity("1700000000000000", "192.0.2.1", "5432", "") == identity("1700000000000000", "198.51.100.1", "5432", ""), false)

	d := newTestDB(t)
	pinnedRunner(t, d, func(r *runner) {
		ctx := context.Background()
		readable, err := serverIdentity(ctx, r.lockQuery)
		if err != nil || !strings.HasPrefix(readable, "system ") || strings.Contains(readable, " port ") {
			t.Fatalf("identity = %q, %v; want the system identifier and start time only", readable, err)
		}
		// A role that may not read pg_control_system().
		denied := func(ctx context.Context, sql string, args ...string) ([][]string, error) {
			if strings.Contains(sql, "pg_control_system") {
				return nil, runnerSQL(&pgconn.PgError{Code: "42501"})
			}
			return r.lockQuery(ctx, sql, args...)
		}
		fallback, err := serverIdentity(ctx, denied)
		if err != nil || !strings.HasPrefix(fallback, "started ") || !strings.Contains(fallback, " port ") {
			t.Fatalf("identity = %q, %v; want the start time, address and port", fallback, err)
		}
	})
}

// A concurrent index build waits for every transaction holding a snapshot older than
// its build, also one that never touches the table. That wait is bounded by the longer
// concurrent lock timeout, not the run's short lock_timeout, so the build outwaits an
// unrelated long reader (a report, a backup) and ends applied without a retry.
func TestApplyConcurrentBuildOutwaitsAnUnrelatedSnapshot(t *testing.T) {
	d := newTestDB(t)
	wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT)}), VerdictApplied)
	d.exec(`INSERT INTO t SELECT g, 'a', 'b' FROM generate_series(1, 1000) g`)
	reader, err := d.other.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Rollback() }()
	// The first query takes the transaction's snapshot; pg_class, never t.
	if _, err := reader.Exec(`SELECT count(*) FROM pg_class`); err != nil {
		t.Fatal(err)
	}
	hooks := fastHooks()
	hold := 10 * hooks.lockTimeout
	ended := make(chan struct{})
	timer := time.AfterFunc(hold, func() { _ = reader.Commit(); close(ended) })
	defer timer.Stop()
	set := files("001_t.sql", createT,
		"002_i.sql", noTx+"CREATE INDEX CONCURRENTLY IF NOT EXISTS t_a ON t (a);\nREINDEX INDEX CONCURRENTLY t_a;\nDROP INDEX CONCURRENTLY IF EXISTS t_a;")
	start := time.Now()
	hooks.concurrentLockTimeout = 30 * time.Second
	r := d.apply(ApplyInput{Files: set, hooks: hooks})
	took := time.Since(start)
	wantVerdict(t, r, VerdictApplied)
	select {
	case <-ended:
	default:
		t.Fatalf("the run ended after %s, before the reader did", took)
	}
	if took < hold {
		t.Fatalf("the run took %s; it cannot finish before the reader ends after %s", took, hold)
	}
	wantEqual(t, "retries", r.res.Steps[0].Retries, 0)
	if !strings.Contains(r.log, "002_i.sql statement 1 is still running after") {
		t.Fatalf("log does not report the long wait:\n%s", r.log)
	}
}

// A concurrent lock timeout below a millisecond is one millisecond, never 0, which would
// turn lock_timeout off and let the build wait without a bound.
func TestApplySubMillisecondConcurrentLockTimeout(t *testing.T) {
	d := newTestDB(t)
	wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT)}), VerdictApplied)
	d.exec(`INSERT INTO t SELECT g, 'a', 'b' FROM generate_series(1, 1000) g`)
	hold := 5 * time.Second
	ended := d.holdSnapshot(hold)
	set := files("001_t.sql", createT, "002_i.sql", noTx+"CREATE INDEX CONCURRENTLY IF NOT EXISTS t_a ON t (a);")
	r := d.apply(ApplyInput{Files: set, hooks: withConcurrentLockTimeout(500 * time.Microsecond)})
	wantVerdict(t, r, VerdictFailed)
	wantEqual(t, "errors", r.res.Errors, []RunError{{SQLState: "55P03", Condition: "lock_not_available", File: "002_i.sql", Statement: 1,
		Message: "the statement exceeded its lock timeout of 1ms"}})
	select {
	case <-ended:
		t.Fatalf("the run waited for the reader to end")
	default:
	}
}

// After a concurrent index statement the run's short lock timeout is set again before the
// runner's own SQL in the same session: a trigger on the ledger records the lock_timeout
// each ledger write runs under.
func TestApplyRestoresTheRunLockTimeoutAfterAConcurrentStatement(t *testing.T) {
	d := newTestDB(t)
	wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT)}), VerdictApplied)
	d.exec(`CREATE TABLE public.ledger_lock (step text, lock_timeout text)`)
	d.exec(`CREATE FUNCTION public.record_lock() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	INSERT INTO public.ledger_lock VALUES (NEW.name, pg_catalog.current_setting('lock_timeout'));
	RETURN NEW;
END $$`)
	d.exec(`CREATE TRIGGER record_lock AFTER INSERT OR UPDATE ON zentoris.schema_migrations FOR EACH ROW EXECUTE FUNCTION public.record_lock()`)
	set := files("001_t.sql", createT,
		"002_i.sql", noTx+"CREATE INDEX CONCURRENTLY IF NOT EXISTS t_a ON t (a);\nREINDEX INDEX CONCURRENTLY t_a;\nDROP INDEX CONCURRENTLY IF EXISTS t_a;")
	r := d.apply(ApplyInput{Files: set, hooks: withConcurrentLockTimeout(30 * time.Second)})
	wantVerdict(t, r, VerdictApplied)
	got := d.strings(`SELECT DISTINCT lock_timeout FROM public.ledger_lock WHERE step = '002_i.sql'`)
	wantEqual(t, "lock_timeout of the ledger writes", got, []string{"200ms"})
}
