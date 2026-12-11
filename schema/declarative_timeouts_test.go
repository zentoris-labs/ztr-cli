package schema

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// probeTable is created by each step below; probeSettings records, as statement k, the
// lock_timeout and statement_timeout in force, in milliseconds.
const probeTable = "CREATE TABLE public.probe (k int, lock_ms text, stmt_ms text)"

func probeSettings(k string) string {
	return "INSERT INTO public.probe SELECT " + k + ", (SELECT setting FROM pg_settings WHERE name = 'lock_timeout'), (SELECT setting FROM pg_settings WHERE name = 'statement_timeout')"
}

// timedLineage is v1 of the fixture and v2, whose step is the given statements; schema
// is the SQL of the step that changes the schema, for v2's hash.
func timedLineage(t *testing.T, f declFixture, schema []string, step ...DeclarativeStatement) DeclarativeInput {
	t.Helper()
	return DeclarativeInput{Target: "v2", Versions: []DeclarativeVersion{
		{Ref: "v1", DeclaredHash: declared("v1"), Declared: declV1, Step: stmts(declV1)},
		{Ref: "v2", Parent: "v1", DeclaredHash: declared("v2"), Declared: createScript(declV1, schema), Step: step},
	}}
}

// releaseWhenWaiting calls release once a statement starting with prefix has waited
// for a lock for longer than wait - longer than the run's own lock timeout - and returns
// whether it saw that. Call the returned func after the run.
func (d *testDB) releaseWhenWaiting(prefix string, wait time.Duration, release func()) (seen func() bool) {
	done := make(chan bool, 1)
	go func() {
		defer release()
		for start := time.Now(); time.Since(start) < 50*time.Second; time.Sleep(20 * time.Millisecond) {
			var n int
			err := d.db.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE pid <> pg_backend_pid() AND datname = current_database()
AND wait_event_type = 'Lock' AND starts_with(query, $1) AND clock_timestamp() - query_start > $2::interval`,
				prefix, fmt.Sprintf("%d milliseconds", wait.Milliseconds())).Scan(&n)
			if err == nil && n > 0 {
				done <- true
				return
			}
		}
		done <- false
	}()
	return func() bool { return <-done }
}

func TestDeclarativeStatementTimeout(t *testing.T) {
	f := fixture(t)
	for _, tc := range []struct {
		name    string
		sleep   string
		timeout int64
		want    Verdict
	}{
		{"over", "0.5", 100, VerdictFailed},
		{"under", "0.05", 2000, VerdictApplied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestDB(t)
			wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
			in := timedLineage(t, f, []string{probeTable},
				DeclarativeStatement{SQL: probeTable},
				DeclarativeStatement{SQL: "SELECT pg_sleep(" + tc.sleep + ")", TimeoutMs: tc.timeout},
			)
			r := d.declare(in)
			wantVerdict(t, r, tc.want)
			if tc.want == VerdictApplied {
				wantEqual(t, "ledger", d.ledgerRows(), []string{"create:v1 declarative-create applied 1", "step:v2 declarative-step applied 2"})
				return
			}
			wantEqual(t, "error", r.res.Errors[0], RunError{SQLState: "57014", Condition: "query_canceled", File: "v2", Statement: 2,
				Message: "the statement exceeded its timeout of 100ms"})
			wantEqual(t, "ledger", d.ledgerRows(), []string{"create:v1 declarative-create applied 1"})
			if d.exists("public.probe") {
				t.Fatal("the failed transactional step left its table")
			}
		})
	}
}

// A statement's own lock timeout, not the run's, bounds how long it waits for a lock.
// The lock is held on a table outside the owned namespaces, so only the statement, not
// the run's catalog reads, waits for it.
func TestDeclarativeStatementLockTimeout(t *testing.T) {
	f := fixture(t)
	blocked := func(d *testDB) {
		d.exec("CREATE SCHEMA elsewhere")
		d.exec("CREATE TABLE elsewhere.held (id int)")
	}
	t.Run("longer than the run's", func(t *testing.T) {
		d := newTestDB(t)
		wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
		blocked(d)
		release := d.holdLock("elsewhere.held")
		in := timedLineage(t, f, []string{probeTable},
			DeclarativeStatement{SQL: probeTable},
			DeclarativeStatement{SQL: "SELECT count(*) FROM elsewhere.held", LockTimeoutMs: 30000},
		)
		in.hooks = fastHooks() // the run's lock_timeout is 200ms
		in.hooks.maxAttempts = 1
		seen := d.releaseWhenWaiting("SELECT count(*) FROM elsewhere.held", time.Second, release)
		r := d.declare(in)
		if !seen() {
			t.Fatal("the statement was never seen waiting for the lock past the run's lock timeout")
		}
		wantVerdict(t, r, VerdictApplied)
	})
	t.Run("shorter than the run's", func(t *testing.T) {
		d := newTestDB(t)
		wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
		blocked(d)
		d.holdLock("elsewhere.held")
		in := timedLineage(t, f, []string{probeTable},
			DeclarativeStatement{SQL: probeTable},
			DeclarativeStatement{SQL: "SELECT count(*) FROM elsewhere.held", LockTimeoutMs: 100},
		)
		in.hooks = fastHooks()
		in.hooks.lockTimeout = 20 * time.Second
		in.hooks.maxAttempts = 2
		start := time.Now()
		r := d.declare(in)
		wantVerdict(t, r, VerdictFailed)
		// Under the run's lock timeout its two attempts alone would take 40s.
		if took := time.Since(start); took > 30*time.Second {
			t.Fatalf("the run took %s; the statement waited past its own lock timeout:\n%s", took, r.log)
		}
		wantEqual(t, "error", r.res.Errors[0], RunError{SQLState: "55P03", Condition: "lock_not_available", File: "v2", Statement: 2,
			Message: "the statement exceeded its lock timeout of 100ms"})
		if n := strings.Count(r.log, "lock timeout in step:v2@"); n != 1 {
			t.Fatalf("%d lock-timeout retries logged, want 1:\n%s", n, r.log)
		}
		wantEqual(t, "ledger", d.ledgerRows(), []string{"create:v1 declarative-create applied 1"})
	})
}

// A statement's limits bound only that statement: the next one runs under the run's
// (lock_timeout 200ms from fastHooks, statement_timeout 0), in a transactional step and
// in one that runs statement by statement, and a statement without limits runs as
// before.
func TestDeclarativeStatementLimitsDoNotCarryOver(t *testing.T) {
	f := fixture(t)
	index := "CREATE INDEX CONCURRENTLY probe_k ON public.probe (k)"
	for _, tc := range []struct {
		name   string
		schema []string
		step   []DeclarativeStatement
		want   []string
	}{
		{"transactional", []string{probeTable}, []DeclarativeStatement{
			{SQL: probeTable},
			{SQL: probeSettings("1"), TimeoutMs: 1234, LockTimeoutMs: 4321},
			{SQL: probeSettings("2")},
			{SQL: probeSettings("3"), LockTimeoutMs: 999},
			{SQL: probeSettings("4"), TimeoutMs: 5678},
		}, []string{"1 4321 1234", "2 200 0", "3 999 0", "4 200 5678"}},
		{"txmode none", []string{probeTable, index}, []DeclarativeStatement{
			{SQL: probeTable},
			{SQL: probeSettings("1"), TimeoutMs: 1234, LockTimeoutMs: 4321},
			{SQL: index, TimeoutMs: 3000, LockTimeoutMs: 3000},
			{SQL: probeSettings("2")},
		}, []string{"1 4321 1234", "2 200 0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestDB(t)
			wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
			r := d.declare(timedLineage(t, f, tc.schema, tc.step...))
			wantVerdict(t, r, VerdictApplied)
			wantEqual(t, "settings", d.strings(`SELECT k || ' ' || lock_ms || ' ' || stmt_ms FROM public.probe ORDER BY k`), tc.want)
		})
	}
}

// A statement that runs alone (txmode none) runs under its own limits, in its own
// session; one over them fails the step, which a later run resumes by position.
func TestDeclarativeRunsAloneStatementHonoursItsLimits(t *testing.T) {
	f := fixture(t)
	index := "CREATE INDEX CONCURRENTLY orders_note ON public.orders (note)"
	// A concurrent build waits for the open transaction below to end.
	blocker := func(d *testDB) (release func()) {
		tx, err := d.other.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO public.orders VALUES (1, 'a')`); err != nil {
			t.Fatal(err)
		}
		release = func() { _ = tx.Rollback() }
		t.Cleanup(release)
		return release
	}
	lineage := func(lockMs, timeoutMs int64) DeclarativeInput {
		in := timedLineage(t, f, []string{probeTable, index},
			DeclarativeStatement{SQL: probeTable},
			DeclarativeStatement{SQL: index, TimeoutMs: timeoutMs, LockTimeoutMs: lockMs},
			DeclarativeStatement{SQL: probeSettings("1")},
		)
		in.hooks = fastHooks()
		in.hooks.maxAttempts = 1
		// Bounds the cleanup drop of the INVALID index a failed build leaves while the
		// blocker still holds its transaction open.
		in.hooks.concurrentLockTimeout = time.Second
		return in
	}

	t.Run("lock timeout longer than the run's", func(t *testing.T) {
		d := newTestDB(t)
		wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
		seen := d.releaseWhenWaiting("CREATE INDEX CONCURRENTLY", time.Second, blocker(d))
		r := d.declare(lineage(30000, 0))
		if !seen() {
			t.Fatal("the statement was never seen waiting past the run's lock timeout")
		}
		wantVerdict(t, r, VerdictApplied)
		wantEqual(t, "settings", d.strings(`SELECT lock_ms || ' ' || stmt_ms FROM public.probe`), []string{"200 0"})
	})

	t.Run("over its timeout without its own lock timeout", func(t *testing.T) {
		d := newTestDB(t)
		wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
		blocker(d)
		r := d.declare(lineage(0, 300))
		wantVerdict(t, r, VerdictFailed)
		wantEqual(t, "error", r.res.Errors[0], RunError{SQLState: "57014", Condition: "query_canceled", File: "v2", Statement: 2,
			Message: "the statement exceeded its timeout of 300ms"})
	})

	t.Run("over its timeout", func(t *testing.T) {
		d := newTestDB(t)
		wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
		release := blocker(d)
		in := lineage(20000, 300)
		r := d.declare(in)
		wantVerdict(t, r, VerdictFailed)
		wantEqual(t, "error", r.res.Errors[0], RunError{SQLState: "57014", Condition: "query_canceled", File: "v2", Statement: 2,
			Message: "the statement exceeded its timeout of 300ms"})
		wantEqual(t, "ledger", d.ledgerRows(), []string{"create:v1 declarative-create applied 1", "step:v2 declarative-step running 1"})

		// The blocker gone, a later run resumes after the statement recorded.
		release()
		r = d.declare(lineage(0, 0))
		wantVerdict(t, r, VerdictApplied)
		wantEqual(t, "resumed from", r.res.Steps[0].ResumedFrom, 1)
		wantEqual(t, "ledger", d.ledgerRows(), []string{"create:v1 declarative-create applied 1", "step:v2 declarative-step applied 3"})
		wantEqual(t, "INVALID indexes", d.strings(`SELECT indexrelid::regclass::text FROM pg_index WHERE NOT indisvalid`), []string{})
	})
}

func TestParseStepTimeouts(t *testing.T) {
	plain := stmts([]string{probeTable, probeSettings("1")})
	timed := []DeclarativeStatement{{SQL: probeTable, TimeoutMs: 1}, {SQL: probeSettings("1"), LockTimeoutMs: maxTimeoutMs}}
	a, msg := parseStep(plain)
	if msg != "" {
		t.Fatal(msg)
	}
	b, msg := parseStep(timed)
	if msg != "" {
		t.Fatal(msg)
	}
	// The limits are not part of what a resume compares.
	wantEqual(t, "checksum", b.checksum, a.checksum)
	wantEqual(t, "digest", statementsDigest(b.stmts), statementsDigest(a.stmts))
	wantEqual(t, "limits", [2]int64{b.stmts[0].timeoutMs, b.stmts[1].lockTimeoutMs}, [2]int64{1, maxTimeoutMs})

	for _, bad := range []DeclarativeStatement{
		{SQL: probeTable, TimeoutMs: -1},
		{SQL: probeTable, LockTimeoutMs: -1},
		{SQL: probeTable, TimeoutMs: maxTimeoutMs + 1},
		{SQL: probeTable, LockTimeoutMs: maxTimeoutMs + 1},
	} {
		if _, msg := parseStep([]DeclarativeStatement{{SQL: probeTable}, bad}); msg != "statement 2: a timeout must be 0 to 2147483647 milliseconds" {
			t.Fatalf("parseStep(%+v) = %q", bad, msg)
		}
	}
}

func TestDeclarativeStatementJSON(t *testing.T) {
	var v DeclarativeVersion
	if err := json.Unmarshal([]byte(`{"ref":"v1","hash":{},"step":[{"sql":"SELECT 1"},{"sql":"REFRESH MATERIALIZED VIEW m","timeoutMs":1200000,"lockTimeoutMs":5000}]}`), &v); err != nil {
		t.Fatal(err)
	}
	wantEqual(t, "step", v.Step, []DeclarativeStatement{{SQL: "SELECT 1"}, {SQL: "REFRESH MATERIALIZED VIEW m", TimeoutMs: 1200000, LockTimeoutMs: 5000}})
	out, err := json.Marshal(v.Step[0])
	if err != nil {
		t.Fatal(err)
	}
	wantEqual(t, "json", string(out), `{"sql":"SELECT 1"}`)
}

// A statement's limits end with it: the runner's own SQL after the last statement of a
// transactional step (the ledger write, the catalog hash, the COMMIT) runs under the
// run's lock timeout, not the statement's. Another session holds a lock on the ledger
// while that statement runs, so the ledger write waits for it.
func TestDeclarativeStatementLimitsEndWithTheStatement(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
	sleep := "SELECT pg_sleep(2)"
	in := timedLineage(t, f, []string{probeTable},
		DeclarativeStatement{SQL: probeTable},
		DeclarativeStatement{SQL: sleep, LockTimeoutMs: 50},
	)
	in.hooks = fastHooks()
	in.hooks.lockTimeout = 20 * time.Second
	in.hooks.maxAttempts = 3
	held := make(chan bool, 1)
	go func() {
		for start := time.Now(); time.Since(start) < 50*time.Second; time.Sleep(10 * time.Millisecond) {
			var n int
			if d.db.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE pid <> pg_backend_pid() AND datname = current_database()
AND query = $1 AND state = 'active'`, sleep).Scan(&n) != nil || n == 0 {
				continue
			}
			tx, err := d.other.Begin()
			if err != nil {
				break
			}
			_, err = tx.Exec(`LOCK TABLE zentoris.schema_migrations IN SHARE MODE`)
			held <- err == nil
			time.Sleep(3 * time.Second)
			_ = tx.Rollback()
			return
		}
		held <- false
	}()
	r := d.declare(in)
	if !<-held {
		t.Fatal("the ledger was never locked while the statement ran")
	}
	wantVerdict(t, r, VerdictApplied)
	if n := strings.Count(r.log, "lock timeout in"); n != 0 {
		t.Fatalf("%d lock timeouts: the statement's lock timeout bounded the runner's SQL after it:\n%s", n, r.log)
	}
}

// A 55P03 that is not a lock timeout - NOWAIT - is reported as it is, not as the
// statement's own lock timeout, even after the statement ran longer than that.
func TestDeclarativeNowaitIsNotTheStatementsLockTimeout(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
	d.exec("CREATE SCHEMA elsewhere")
	d.exec("CREATE TABLE elsewhere.held (id int)")
	d.exec(`CREATE FUNCTION elsewhere.lock_late() RETURNS void LANGUAGE plpgsql AS $f$
BEGIN
	PERFORM pg_sleep(0.3);
	LOCK TABLE elsewhere.held IN ACCESS EXCLUSIVE MODE NOWAIT;
END$f$`)
	d.holdLock("elsewhere.held")
	in := timedLineage(t, f, []string{probeTable},
		DeclarativeStatement{SQL: probeTable},
		DeclarativeStatement{SQL: "SELECT elsewhere.lock_late()", LockTimeoutMs: 100},
	)
	in.hooks = fastHooks()
	in.hooks.maxAttempts = 1
	r := d.declare(in)
	wantVerdict(t, r, VerdictFailed)
	e := r.res.Errors[0]
	wantEqual(t, "error", [4]string{e.SQLState, e.File, fmt.Sprint(e.Statement), e.Message}, [4]string{"55P03", "v2", "2", ""})
}

// holdSnapshot opens a REPEATABLE READ transaction on another session whose snapshot,
// taken by reading pg_class, never touches the migrated tables, and commits it after
// hold. The returned channel is closed once it has committed.
func (d *testDB) holdSnapshot(hold time.Duration) (ended <-chan struct{}) {
	d.t.Helper()
	release := d.openSnapshot()
	done := make(chan struct{})
	timer := time.AfterFunc(hold, func() { release(); close(done) })
	d.t.Cleanup(func() { timer.Stop() })
	return done
}

// openSnapshot opens a repeatable-read reader on the database, whose snapshot a
// concurrent index build waits for, until release commits it.
func (d *testDB) openSnapshot() (release func()) {
	d.t.Helper()
	reader, err := d.other.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		d.t.Fatal(err)
	}
	d.t.Cleanup(func() { _ = reader.Rollback() })
	if _, err := reader.Exec(`SELECT count(*) FROM pg_class`); err != nil {
		d.t.Fatal(err)
	}
	return func() { _ = reader.Commit() }
}

// A concurrent index statement that carries its own short lock timeout - as every CREATE
// INDEX CONCURRENTLY a schema compiler emits may - still outwaits an unrelated old
// snapshot: it waits under the larger of its own and the run's concurrent lock timeout.
func TestDeclarativeConcurrentBuildOutwaitsAnUnrelatedSnapshot(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
	d.exec(`INSERT INTO public.orders SELECT g, 'n' FROM generate_series(1, 1000) g`)
	index := "CREATE INDEX CONCURRENTLY orders_note ON public.orders (note)"
	in := timedLineage(t, f, []string{index}, DeclarativeStatement{SQL: index, LockTimeoutMs: 200})
	in.hooks = fastHooks() // the run's lock_timeout is 200ms, the statement's own too
	// The reader ends only once the build has waited for it ten times the lock timeouts,
	// however long the run took to get there.
	hold := 10 * in.hooks.lockTimeout
	seen := d.releaseWhenWaiting("CREATE INDEX CONCURRENTLY", hold, d.openSnapshot())
	r := d.declare(in)
	wantVerdict(t, r, VerdictApplied)
	if !seen() {
		t.Fatalf("the build was never seen waiting %s for the reader", hold)
	}
	wantEqual(t, "retries", r.res.Steps[0].Retries, 0)
	if !strings.Contains(r.log, "statement 1 is still running after") || !strings.Contains(r.log, "up to 10m0s per wait") {
		t.Fatalf("log does not report the long wait under the 10-minute default:\n%s", r.log)
	}
}

// The concurrent lock timeout bounds each wait of a concurrent index
// statement: one that runs out fails the statement without another attempt.
func TestDeclarativeConcurrentLockTimeout(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
	d.exec(`INSERT INTO public.orders SELECT g, 'n' FROM generate_series(1, 1000) g`)
	index := "CREATE INDEX CONCURRENTLY orders_note ON public.orders (note)"
	in := timedLineage(t, f, []string{index}, DeclarativeStatement{SQL: index, LockTimeoutMs: 200})
	in.hooks = fastHooks()
	in.hooks.concurrentLockTimeout = 500 * time.Millisecond
	d.holdSnapshot(30 * time.Second)
	r := d.declare(in)
	wantVerdict(t, r, VerdictFailed)
	wantEqual(t, "error", r.res.Errors[0], RunError{SQLState: "55P03", Condition: "lock_not_available", File: "v2", Statement: 1,
		Message: "the statement exceeded its lock timeout of 500ms"})
	if strings.Contains(r.log, "retrying") {
		t.Fatalf("the run retried a final wait:\n%s", r.log)
	}
}
