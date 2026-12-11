package schema

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// viewV1 is a table and a view over it: reading the view's definition locks the table.
var (
	viewV1 = []string{
		"CREATE TABLE public.base (id bigint PRIMARY KEY)",
		"CREATE VIEW public.base_ids AS SELECT id FROM public.base",
	}
	viewV2 = []string{"CREATE TABLE public.extra (id bigint)", "CREATE INDEX CONCURRENTLY extra_id ON public.extra (id)"}
)

// viewLineage is v1, a view over a table, and v2, which adds a table and, statement by
// statement, an index on it.
func viewLineage(t *testing.T) DeclarativeInput {
	t.Helper()
	return DeclarativeInput{Target: "v2", Versions: []DeclarativeVersion{
		{Ref: "v1", DeclaredHash: declared("v1"), Declared: viewV1, Step: stmts(viewV1)},
		{Ref: "v2", Parent: "v1", DeclaredHash: declared("v2"), Declared: createScript(viewV1, viewV2), Step: stmts(viewV2)},
	}}
}

// viewDB is a database at v1 of in.
func viewDB(t *testing.T, in DeclarativeInput) *testDB {
	t.Helper()
	d := newTestDB(t)
	v1 := in
	v1.Target, v1.Versions = "v1", in.Versions[:1]
	v1.CreateScript = stmts(viewV1)
	wantVerdict(t, d.declare(v1), VerdictApplied)
	return d
}

// interruptIndex runs in until its index statement, which runs alone, waits for a lock,
// and ends that session there, so the step stays running with a leftover to clean up.
func (d *testDB) interruptIndex(t *testing.T, in DeclarativeInput) {
	t.Helper()
	in.hooks = fastHooks()
	in.hooks.lockTimeout = 30 * time.Second
	in.hooks.afterUnit = func(file string, done int, pid uint32) {
		if !strings.HasPrefix(file, "step:v2@") || done != 1 {
			return
		}
		release := d.holdLock("public.extra")
		d.releaseWhenWaiting("CREATE INDEX CONCURRENTLY", 0, func() {
			// Only this database's backend waiting in the step's index statement.
			_, _ = d.db.Exec(`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = current_database()
AND pid <> pg_backend_pid() AND wait_event_type = 'Lock' AND query = $1`, viewV2[1])
			release()
		})
	}
	wantVerdict(t, d.declare(in), VerdictFailed)
	wantEqual(t, "ledger", d.strings(`SELECT split_part(name, '@', 1) || ' ' || status || ' ' || statements_done || ' ' || (cleanup_target IS NOT NULL) FROM zentoris.schema_migrations ORDER BY name`),
		[]string{"create:v1 applied 2 false", "step:v2 running 1 true"})
}

// releaseAfterLockWaits calls release once the run hit at least n lock timeouts and
// another session is seen waiting for a lock on table again, and returns whether it saw
// that. done ends the wait unseen. Call the returned func after the run.
func (d *testDB) releaseAfterLockWaits(table string, timeouts *atomic.Int32, n int32, done <-chan struct{}, release func()) (seen func() bool) {
	res := make(chan bool, 1)
	go func() {
		defer release()
		for start := time.Now(); time.Since(start) < 50*time.Second; time.Sleep(5 * time.Millisecond) {
			select {
			case <-done:
				res <- false
				return
			default:
			}
			if timeouts.Load() < n {
				continue
			}
			var waiting int
			err := d.db.QueryRow(`SELECT count(*) FROM pg_locks WHERE NOT granted AND locktype = 'relation' AND relation = $1::regclass`, table).Scan(&waiting)
			if err == nil && waiting > 0 {
				res <- true
				return
			}
		}
		res <- false
	}()
	return func() bool { return <-res }
}

// A catalog read that waits behind a lock on a view's base table, for longer than the
// reads that wait for the catalog to stop changing would last, is retried with backoff
// and the run applies.
func TestDeclarativeCatalogReadWaitsOutLock(t *testing.T) {
	in := viewLineage(t)
	for _, tc := range []struct {
		name, read         string
		afterPlan, cleanup bool
	}{
		{"plan", "the catalog read of the plan", false, false},
		{"before step", "the catalog read before step v2", true, false},
		{"after cleanup", "the catalog read after the cleanup", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := viewDB(t, in)
			if tc.cleanup {
				d.interruptIndex(t, in)
			}
			var timeouts atomic.Int32
			done := make(chan struct{})
			var seen func() bool
			hold := func() {
				seen = d.releaseAfterLockWaits("public.base", &timeouts, catalogReadAttempts, done, d.holdLock("public.base"))
			}
			in := in
			in.hooks = fastHooks()
			in.hooks.lockTimeout = 500 * time.Millisecond
			in.hooks.maxAttempts = 20
			in.hooks.onLockTimeout = func(string, int) { timeouts.Add(1) }
			if tc.afterPlan {
				in.hooks.afterPlan = hold
			} else {
				hold()
			}
			r := d.declare(in)
			close(done)
			if seen == nil || !seen() {
				t.Fatalf("the read was never seen waiting after %d lock timeouts (%d seen); verdict %q, errors %+v\nlog:\n%s",
					catalogReadAttempts, timeouts.Load(), r.res.Verdict, r.res.Errors, r.log)
			}
			wantVerdict(t, r, VerdictApplied)
			if n := strings.Count(r.log, "lock timeout in "+tc.read+" (attempt"); n < catalogReadAttempts {
				t.Fatalf("%d lock timeouts of %s logged, want at least %d:\n%s", n, tc.read, catalogReadAttempts, r.log)
			}
			if tc.afterPlan && !tc.cleanup && r.res.Steps[0].Retries < catalogReadAttempts {
				t.Fatalf("step retries = %d, want the catalog read's %d or more", r.res.Steps[0].Retries, catalogReadAttempts)
			}
			wantEqual(t, "ledger", d.ledgerRows(), []string{"create:v1 declarative-create applied 2", "step:v2 declarative-step applied 2"})
		})
	}
}

// A catalog read whose lock outlasts the run's attempts fails as a lock timeout naming
// the read, and applies nothing.
func TestDeclarativeCatalogReadLockBudget(t *testing.T) {
	in := viewLineage(t)
	for _, tc := range []struct {
		name, read, file   string
		afterPlan, cleanup bool
	}{
		{"plan", "the catalog read of the plan", "", false, false},
		{"before step", "the catalog read before step v2", "v2", true, false},
		{"after cleanup", "the catalog read after the cleanup", "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := viewDB(t, in)
			if tc.cleanup {
				d.interruptIndex(t, in)
			}
			in := in
			in.hooks = fastHooks()
			in.hooks.maxAttempts = 3
			if tc.afterPlan {
				in.hooks.afterPlan = func() { d.holdLock("public.base") }
			} else {
				d.holdLock("public.base")
			}
			r := d.declare(in)
			wantVerdict(t, r, VerdictFailed)
			wantEqual(t, "errors", r.res.Errors, []RunError{{SQLState: "55P03", Condition: "lock_not_available", File: tc.file,
				Message: tc.read + " timed out waiting for a lock 3 times: another session held a lock the catalog read needs (a view's or rule's definition locks its base tables)"}})
			if n := strings.Count(r.log, "lock timeout in "+tc.read+" (attempt"); n != 2 {
				t.Fatalf("%d lock-timeout retries logged, want 2:\n%s", n, r.log)
			}
			if tc.cleanup {
				wantEqual(t, "ledger", d.ledgerRows(), []string{"create:v1 declarative-create applied 2", "step:v2 declarative-step running 1"})
				return
			}
			wantEqual(t, "ledger", d.ledgerRows(), []string{"create:v1 declarative-create applied 2"})
			if d.exists("public.extra") {
				t.Fatal("the step ran")
			}
		})
	}
}

// A catalog that changes at every read still fails as a changing catalog, after
// exactly catalogReadAttempts reads that did not wait out a lock.
func TestDeclarativeCatalogKeepsChanging(t *testing.T) {
	in := viewLineage(t)
	for _, waits := range []int32{0, 3} {
		t.Run(fmt.Sprintf("%d lock timeouts", waits), func(t *testing.T) {
			d := viewDB(t, in)
			var timeouts atomic.Int32
			done := make(chan struct{})
			seen := func() bool { return true }
			if waits > 0 {
				seen = d.releaseAfterLockWaits("public.base", &timeouts, waits, done, d.holdLock("public.base"))
			}
			reads := 0
			in := in
			in.hooks = fastHooks()
			in.hooks.maxAttempts = 20
			in.hooks.onLockTimeout = func(string, int) { timeouts.Add(1) }
			in.hooks.afterCatalogRead = func() {
				reads++
				d.exec(fmt.Sprintf("CREATE TABLE public.churn_%d (id int)", reads))
			}
			r := d.declare(in)
			close(done)
			if !seen() {
				t.Fatalf("the read was never seen waiting after %d lock timeouts\nlog:\n%s", waits, r.log)
			}
			wantVerdict(t, r, VerdictFailed)
			wantEqual(t, "errors", r.res.Errors, []RunError{{Message: "the catalog kept changing while the run read it"}})
			wantEqual(t, "reads", reads, catalogReadAttempts)
			if got := timeouts.Load(); got < waits {
				t.Fatalf("%d lock timeouts, want at least %d", got, waits)
			}
			wantEqual(t, "ledger", d.ledgerRows(), []string{"create:v1 declarative-create applied 2"})
		})
	}
}

// A catalog that stays the same while its reads alternate with lock timeouts is read as
// stable: the read before a lock timeout and the one after it agree, and the run applies.
func TestDeclarativeCatalogStableBetweenLocks(t *testing.T) {
	in := viewLineage(t)
	d := viewDB(t, in)
	var mu sync.Mutex
	var release func()
	timeouts := 0
	in.hooks = fastHooks()
	in.hooks.maxAttempts = 20
	// Every read that got through is followed by a lock the next read times out on.
	in.hooks.afterCatalogRead = func() {
		mu.Lock()
		defer mu.Unlock()
		release = d.holdLock("public.base")
	}
	in.hooks.onLockTimeout = func(string, int) {
		mu.Lock()
		defer mu.Unlock()
		timeouts++
		if release != nil {
			release()
			release = nil
		}
	}
	r := d.declare(in)
	wantVerdict(t, r, VerdictApplied)
	if timeouts == 0 {
		t.Fatalf("no read timed out waiting for the lock\nlog:\n%s", r.log)
	}
	wantEqual(t, "ledger", d.ledgerRows(), []string{"create:v1 declarative-create applied 2", "step:v2 declarative-step applied 2"})
}
