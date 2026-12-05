package schema

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"
	"github.com/jackc/pgx/v5/stdlib"
)

// Apply applies the pending steps of a versioned file set to the database, one file per
// step in file-name order, and returns the run's Result. The error is nil unless the
// verdict is refused or failed; it is then the first of Result.Errors, a RunError.
//
// A run holds one connection of db for its whole length, only for a session advisory
// lock that keeps runs on one database apart. The lock is taken by polling, so a run
// waiting for another holds no snapshot and no lock the other could wait for; the
// connection turns off idle_session_timeout and idle_in_transaction_session_timeout and
// is pinged while the run works, and the run checks that it still holds the lock before
// every unit of work and right before every COMMIT. The migrations run on sessions the
// run opens itself with the same connection settings, outside db's pool, so one open
// connection of db is enough, and db's pool limit does not bound the run's connections:
// a run uses one pooled connection and one session of its own at a time. A server that
// refuses a new session for now (53300 too many connections, 57P03 cannot connect now)
// is asked again with backoff; when it keeps refusing, the run fails and a later run
// resumes where it stopped. Every session must reach the server that holds the lock (its
// system identifier and start time match, or its start time, address and port when the
// system identifier is not readable), or the run is refused or fails. The lock must be held by a direct session: behind a transaction-mode
// pooler the check refuses the run, but the session lock may stay on the pooled server
// connection, and later runs then wait until their deadline.
//
// The ledger is the table zentoris.schema_migrations (and zentoris.schema_state), created
// on the first run that applies or adopts anything. Every unit of work - a transactional
// file, and in a txmode none file each group of statements sharing a transaction and
// each statement that runs alone - runs on a fresh session, so session state never
// carries from one unit to the next, interrupted or not. Each unit's first transaction
// reads its ledger row FOR UPDATE and fails the run if another run changed it. The
// ledger is created and written as the role the unit's session started as (a role a
// login role's settings switch to included), never as a role a migration switched to.
// Every session turns transaction_timeout off (on servers that have it), and every
// statement runs with a short lock_timeout and statement_timeout 0, set again before
// each statement (a declarative statement may carry its own, see DeclarativeStatement);
// the run's context is its only other time limit, and a cancelled context
// cancels the running statement on the server. A statement that times out waiting for a
// lock is retried with backoff, and the run fails after a bounded number of attempts.
// A concurrent index statement - CREATE INDEX CONCURRENTLY, REINDEX ... CONCURRENTLY,
// DROP INDEX CONCURRENTLY, and the run's own drop of an INVALID index - takes only a
// SHARE UPDATE EXCLUSIVE lock, which blocks no reads or writes, but waits for every
// transaction in the database older than its build, a backup included. It runs under the
// longer in.ConcurrentLockTimeout (ten minutes unless set) instead, per wait: one
// statement may wait several times, so only ctx bounds its total time. The log reports it
// while it keeps running, and a wait that runs out fails the statement without another
// attempt. ALTER TABLE ... DETACH PARTITION ... CONCURRENTLY keeps the short timeout: it
// takes an ACCESS EXCLUSIVE lock on the partition.
// Each statement is sent through the extended query protocol, so a statement text
// holding two commands is refused by the server instead of running both.
//
// A transactional file runs in one transaction that also writes its ledger row, so a
// failure leaves nothing. A txmode none file keeps a "running" ledger row with a
// statement counter and a digest of the statements run: consecutive statements that
// may share a transaction run in one, each other statement alone, and a later run
// resumes after the last statement recorded - also with changed content, as long as the
// statements already run are unchanged. Before a statement that runs alone, the run
// records which indexes are INVALID and the index the statement names; after it fails,
// and before a later attempt, it drops the new INVALID indexes that statement created
// (DROP INDEX CONCURRENTLY). A CREATE INDEX that leaves its index INVALID, including an
// IF NOT EXISTS that found an INVALID one, has it dropped and is run again; the file
// never ends applied with that index INVALID.
//
// Before anything is applied: a ledger file whose checksum differs from the set's file
// refuses the run; a partly applied file missing from the set refuses it; another
// ledger file missing from the set is noted. With an empty ledger, a database holding no
// objects of its own starts its initial replay; otherwise Adopt or Baseline records
// files as applied, and failing both the run is refused. A pending step not approved by
// in.Approval or in.Approved ends the run as needs-approval, applying nothing - except
// during the initial replay, which lasts until a run ends applied, and only while the
// ledger holds a file the replay recorded or the database is still empty.
//
// db must use the pgx stdlib driver, as a handle from Open does. The run's own sessions
// are opened from the connection settings of the connection it takes from db, so only a
// handle from Open is fully supported: hooks of a handle built another way, such as
// stdlib.OpenDB with OptionBeforeConnect (for example a password fetched per
// connection), are not applied to them.
func Apply(ctx context.Context, db *sql.DB, in ApplyInput) (Result, error) {
	start := time.Now()
	r := &runner{in: in, res: Result{
		Format: ResultFormat, Steps: []StepResult{}, Pending: []PendingStep{},
		Notes: []Finding{}, Errors: []RunError{},
	}, expect: map[string]bool{}, kind: kindVersioned}
	r.settings()
	r.run(ctx, db)
	r.res.DurationMs = time.Since(start).Milliseconds()
	if len(r.res.Errors) > 0 {
		return r.res, r.res.Errors[0]
	}
	return r.res, nil
}

// runner holds the state of one Apply.
type runner struct {
	in  ApplyInput
	res Result
	pc  *pgconn.PgConn // the session of the current unit
	lc  *pgconn.PgConn // the lock connection; it never runs migration SQL
	// lcMu serialises the lock connection between the run and its keep-alive.
	lcMu sync.Mutex
	// logMu serialises the log between the run and a long statement's progress lines.
	logMu sync.Mutex
	// connect opens the session of one unit; release closes it.
	connect func(context.Context) (c *pgconn.PgConn, release func(), err error)

	lockTimeout time.Duration
	// concurrentLockTimeout bounds each lock wait of a concurrent index statement.
	concurrentLockTimeout time.Duration
	maxAttempts           int
	backoff               func(int) time.Duration
	lockPoll              time.Duration
	keepAliveEvery        time.Duration
	afterUnit             func(string, int, uint32)
	onLockTimeout         func(string, int)
	onKeepAlive           func()

	// server identifies the server that holds the run's lock; every unit's session must
	// reach the same one.
	server string
	// ledgerRole is the role the current unit's session started as, quoted; the ledger is
	// created and written as that role.
	ledgerRole string

	// expect holds the ledger rows this run knows exist; every ledger write checks
	// that they still do.
	expect map[string]bool
	// kind is the ledger kind of the steps the run applies; empty means kindVersioned.
	kind string
	// afterStep, when set, runs in the transaction that records a step as applied,
	// after the ledger write and before the COMMIT; an error rolls that transaction back.
	afterStep func(ctx context.Context, m migration) error
	// afterProgress, when set, runs in each transaction that records how far a txmode
	// none file got (done statements, 0 when it starts), before the COMMIT; an error rolls
	// that transaction back.
	afterProgress func(ctx context.Context, m migration, done int) error
	// decl is set for a declarative run (ApplyDeclarative).
	decl *declarative
	// retries counts lock-timeout retries of the current step.
	retries int
	// file and stmt name what is running, for NOTICE lines.
	file string
	stmt int
}

// atLeastMillisecond rounds a positive lock timeout below a millisecond up to one: the
// server takes whole milliseconds, and 0 would turn lock_timeout off.
func atLeastMillisecond(d time.Duration) time.Duration {
	if d > 0 && d < time.Millisecond {
		return time.Millisecond
	}
	return d
}

func (r *runner) settings() {
	r.lockTimeout, r.maxAttempts, r.backoff, r.lockPoll = defaultLockTimeout, defaultMaxAttempts, defaultBackoff, defaultLockPoll
	r.keepAliveEvery = defaultKeepAlive
	r.concurrentLockTimeout = atLeastMillisecond(cmp.Or(r.in.ConcurrentLockTimeout, defaultConcurrentLockTimeout))
	if h := r.in.hooks; h != nil {
		if h.lockTimeout > 0 {
			r.lockTimeout = atLeastMillisecond(h.lockTimeout)
		}
		if h.maxAttempts > 0 {
			r.maxAttempts = h.maxAttempts
		}
		if h.backoff != nil {
			r.backoff = h.backoff
		}
		if h.lockPoll > 0 {
			r.lockPoll = h.lockPoll
		}
		if h.keepAliveEvery > 0 {
			r.keepAliveEvery = h.keepAliveEvery
		}
		r.afterUnit, r.onLockTimeout, r.onKeepAlive = h.afterUnit, h.onLockTimeout, h.onKeepAlive
	}
}

func (r *runner) logf(format string, args ...any) {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	if r.in.Log != nil {
		_, _ = fmt.Fprintf(r.in.Log, format+"\n", args...)
	}
}

// refuse ends the run as refused with one error per message.
func (r *runner) refuse(errs ...RunError) {
	r.res.Verdict = VerdictRefused
	r.res.Errors = append(r.res.Errors, errs...)
	for _, e := range errs {
		r.logf("refused: %s", strings.TrimPrefix(e.Error(), "schema: "))
	}
}

// fail ends the run as failed.
func (r *runner) fail(e RunError) {
	r.res.Verdict = VerdictFailed
	r.res.Errors = append(r.res.Errors, e)
	r.logf("failed: %s", strings.TrimPrefix(e.Error(), "schema: "))
}

// validate checks the input before connecting.
func (r *runner) validate() bool {
	in := &r.in
	if in.RunID == "" {
		b := make([]byte, 16)
		_, _ = rand.Read(b)
		in.RunID = hex.EncodeToString(b)
	} else if !runIDPattern.MatchString(in.RunID) {
		r.refuse(RunError{Message: "the run id must be 1-128 characters of A-Z a-z 0-9 . _ : -"})
		return false
	}
	r.res.RunID = in.RunID
	var errs []RunError
	switch in.Approval {
	case ApproveAll, ApproveAdditiveOnly, ApproveNone:
	default:
		errs = append(errs, RunError{Message: "the approval rule must be all, additive-only or none"})
	}
	total := 0
	for _, c := range in.Files {
		total += len(c)
	}
	switch {
	case len(in.Files) > MaxFiles:
		errs = append(errs, RunError{Message: fmt.Sprintf("the set has %d files; the limit is %d", len(in.Files), MaxFiles)})
	case total > MaxTotalBytes:
		errs = append(errs, RunError{Message: fmt.Sprintf("the set's files total %d bytes; the limit is %d", total, MaxTotalBytes)})
	}
	bad := 0
	for name := range in.Files {
		if checkName(name) != "" {
			bad++
		}
	}
	if bad > 0 {
		errs = append(errs, RunError{Message: fmt.Sprintf("%d file names are not valid migration names: %s", bad, checkName("."))})
	}
	if msg := checkConcurrentLockTimeout(in.ConcurrentLockTimeout); msg != "" {
		errs = append(errs, RunError{Message: msg})
	}
	if in.Adopt != nil && in.Baseline != "" {
		errs = append(errs, RunError{Message: "adopt and baseline exclude each other"})
	}
	if a := in.Adopt; a != nil {
		if a.Tool != AdoptToolDbUp {
			errs = append(errs, RunError{Message: "the only adoptable tool is dbup"})
		}
		if _, _, ok := splitTable(a.Table); !ok {
			errs = append(errs, RunError{Message: "the adopted table must be <schema>.<table>, each a plain identifier of at most 63 characters"})
		}
	}
	if in.Baseline != "" {
		if _, ok := in.Files[in.Baseline]; !ok {
			errs = append(errs, RunError{Message: "the baseline must name a file of the set"})
		}
	}
	if len(errs) > 0 {
		r.refuse(errs...)
		return false
	}
	return true
}

// checkConcurrentLockTimeout explains why d is not a valid concurrent lock timeout, or
// returns "".
func checkConcurrentLockTimeout(d time.Duration) string {
	if d < 0 || d > maxConcurrentLockTimeout {
		return fmt.Sprintf("the concurrent lock timeout must be 0 to %dms", maxConcurrentLockTimeout.Milliseconds())
	}
	return ""
}

// splitTable splits "<schema>.<table>" into its two plain identifiers.
func splitTable(s string) (string, string, bool) {
	schema, table, ok := strings.Cut(s, ".")
	if !ok || !identPattern.MatchString(schema) || !identPattern.MatchString(table) {
		return "", "", false
	}
	return schema, table, true
}

// run takes the lock on one connection of db, then opens a new session for every unit
// of work. The lock connection is discarded afterwards, so the lock never outlives the
// run.
func (r *runner) run(ctx context.Context, db *sql.DB) {
	if r.decl != nil && !r.validateDeclarative() || r.decl == nil && !r.validate() {
		return
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		r.fail(filterError(err, "", 0))
		return
	}
	defer func() { _ = conn.Close() }()
	_ = conn.Raw(func(dc any) error {
		sc, ok := dc.(*stdlib.Conn)
		if !ok {
			r.fail(RunError{Message: "the database handle does not use the pgx driver; open it with schema.Open"})
			return driver.ErrBadConn
		}
		r.lc = sc.Conn().PgConn()
		if r.connect == nil {
			r.connect = r.directSessions(sc.Conn().Config().Config.Copy())
		}
		if r.prepareLockSession(ctx) && r.acquireLock(ctx) && r.recordServer(ctx) {
			stop := r.keepAlive()
			if r.decl != nil {
				r.declarativeSession(ctx)
			} else {
				r.session(ctx)
			}
			stop()
			r.releaseLock()
		}
		return driver.ErrBadConn // never back to the pool: it held the lock
	})
}

// directSessions returns a connect func that opens a new session with the settings of
// the lock connection, outside the handle's pool. Its NOTICEs go to the run's log, and a
// cancelled context cancels the running statement on the server before the session is
// closed, so no statement outlives the run.
func (r *runner) directSessions(cfg *pgconn.Config) func(context.Context) (*pgconn.PgConn, func(), error) {
	cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) { r.logf("%s", noticeLine(n, r.file, r.stmt)) }
	cfg.BuildContextWatcherHandler = func(c *pgconn.PgConn) ctxwatch.Handler {
		return &pgconn.CancelRequestContextWatcherHandler{Conn: c, DeadlineDelay: 5 * time.Second}
	}
	return func(ctx context.Context) (*pgconn.PgConn, func(), error) {
		c, err := pgconn.ConnectConfig(ctx, cfg)
		if err != nil {
			return nil, nil, err
		}
		return c, func() {
			cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = c.Close(cctx)
		}, nil
	}
}

// prepareLockSession keeps the lock connection's session alive however the database or
// role configure idle timeouts, and makes its own queries independent of search_path.
func (r *runner) prepareLockSession(ctx context.Context) bool {
	for _, setting := range []string{"idle_session_timeout", "idle_in_transaction_session_timeout", "statement_timeout", "transaction_timeout"} {
		_, err := r.lockQuery(ctx, `SELECT pg_catalog.set_config($1, '0', false)`, setting)
		var pgErr *pgconn.PgError
		if err != nil && !(errors.As(err, &pgErr) && pgErr.Code == "42704") { // 42704: unknown on an older server
			r.fail(filterError(err, "", 0))
			return false
		}
	}
	if _, err := r.lockQuery(ctx, `SELECT pg_catalog.set_config('search_path', 'pg_catalog', false)`); err != nil {
		r.fail(filterError(err, "", 0))
		return false
	}
	return true
}

// recordServer records which server the lock connection reached.
func (r *runner) recordServer(ctx context.Context) bool {
	id, err := serverIdentity(ctx, r.lockQuery)
	if err != nil {
		r.fail(filterError(err, "", 0))
		return false
	}
	r.server = id
	return true
}

// serverIdentity names the server a session reached. With several hosts in the
// connection settings, a session that cannot connect to one host connects to the next,
// which may be another server.
func serverIdentity(ctx context.Context, q func(context.Context, string, ...string) ([][]string, error)) (string, error) {
	rows, err := q(ctx, `SELECT (pg_catalog.date_part('epoch', pg_catalog.pg_postmaster_start_time()) OPERATOR(pg_catalog.*) 1000000)::pg_catalog.int8::pg_catalog.text,
	coalesce(pg_catalog.host(pg_catalog.inet_server_addr()), ''), coalesce(pg_catalog.inet_server_port()::pg_catalog.text, '')`)
	if err != nil {
		return "", err
	}
	sys, err := q(ctx, `SELECT system_identifier::pg_catalog.text FROM pg_catalog.pg_control_system()`)
	var pgErr *pgconn.PgError
	switch {
	case err == nil:
		return identity(rows[0][0], rows[0][1], rows[0][2], sys[0][0]), nil
	case !errors.As(err, &pgErr) || ctx.Err() != nil:
		return "", err
	}
	return identity(rows[0][0], rows[0][1], rows[0][2], ""), nil
}

// identity is a server's start time (as epoch microseconds, so no TimeZone or DateStyle
// setting changes it) with its system identifier when the role may read it - then one
// server reached at two addresses is the same server - or else with the address and
// port the server sees.
func identity(start, addr, port, system string) string {
	if system != "" {
		return "system " + system + " started " + start
	}
	return "started " + start + " at " + addr + " port " + port
}

// advisoryLockKey's halves, as pg_locks shows a bigint advisory lock.
var advisoryLockHalves = func() [2]string {
	k := uint64(advisoryLockKey)
	return [2]string{fmt.Sprint(uint32(k >> 32)), fmt.Sprint(uint32(k))}
}()

// acquireLock polls for the advisory lock on the lock connection until it is granted
// or ctx ends. Each try is one autocommit statement that does not wait, so a waiting
// run holds no snapshot the active run's CREATE INDEX CONCURRENTLY would wait for, and
// no lock_timeout setting applies to it.
func (r *runner) acquireLock(ctx context.Context) bool {
	waiting := false
	for {
		rows, err := r.lockQuery(ctx, `SELECT pg_catalog.pg_try_advisory_lock($1::pg_catalog.int8)`, fmt.Sprint(advisoryLockKey))
		if err != nil {
			r.fail(filterError(err, "", 0))
			return false
		}
		if rows[0][0] == "t" {
			if waiting {
				r.logf("the other run finished; continuing")
			}
			return true
		}
		if !waiting {
			r.logf("waiting for another run on this database to finish")
			waiting = true
		}
		select {
		case <-time.After(r.lockPoll):
		case <-ctx.Done():
			r.fail(filterError(ctx.Err(), "", 0))
			return false
		}
	}
}

// keepAlive sends a query on the lock connection at an interval while units run on
// other sessions, so nothing between the run and the server closes it as idle. The
// returned func stops it and waits for it.
func (r *runner) keepAlive() (stop func()) {
	done, finished := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		t := time.NewTicker(r.keepAliveEvery)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				_, _ = r.lockQuery(ctx, `SELECT 1`)
				cancel()
				if r.onKeepAlive != nil {
					r.onKeepAlive()
				}
			}
		}
	}()
	return func() { close(done); <-finished }
}

// releaseLock gives the lock back; discarding the connection afterwards would too.
func (r *runner) releaseLock() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = r.lockQuery(ctx, `SELECT pg_catalog.pg_advisory_unlock($1::pg_catalog.int8)`, fmt.Sprint(advisoryLockKey))
}

// checkLock fails when the lock connection's backend no longer holds the lock.
func (r *runner) checkLock(ctx context.Context) error {
	rows, err := r.lockQuery(ctx, `SELECT pg_catalog.count(*) FROM pg_catalog.pg_locks
WHERE locktype = 'advisory' AND granted AND pid = pg_catalog.pg_backend_pid()
	AND classid = $1::pg_catalog.oid AND objid = $2::pg_catalog.oid AND objsubid = 1`, advisoryLockHalves[0], advisoryLockHalves[1])
	switch {
	case err != nil && ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		return runnerErrorf("the run lost the connection that holds its advisory lock; nothing more was committed")
	case rows[0][0] != "1":
		return runnerErrorf("the run no longer holds its advisory lock; connect directly to the database, not through a transaction-mode pooler")
	}
	return nil
}

// lockQuery runs one statement on the lock connection.
func (r *runner) lockQuery(ctx context.Context, sql string, args ...string) ([][]string, error) {
	r.lcMu.Lock()
	defer r.lcMu.Unlock()
	rows, _, err := execParams(ctx, r.lc, sql, args...)
	return rows, runnerSQL(err)
}

// pendingStep is a file the run has to apply.
type pendingStep struct {
	mig         migration
	destructive bool
	resumed     bool
	done        int
	leftover    *leftover
	// newChecksum is set when a partly applied file resumes with changed content.
	newChecksum bool
}

// session plans the run in a session of its own, then applies the pending files.
func (r *runner) session(ctx context.Context) {
	var led ledger
	var adopted []ledgerRow
	var adoption *AdoptionResult
	empty, ok := false, false
	if err := r.unit(ctx, true, func() error {
		var err error
		if led, err = readLedger(ctx, r); err != nil {
			return err
		}
		ok = true
		if len(led.rows) == 0 {
			adopted, adoption, empty, ok = r.adopt(ctx)
		}
		return nil
	}); err != nil {
		if errors.Is(err, ErrOtherServer) {
			r.refuse(filterError(err, "", 0))
			return
		}
		r.fail(filterError(err, "", 0))
		return
	}
	if !ok {
		return
	}
	for _, row := range led.rows {
		if isDeclarativeKind(row.kind) {
			r.refuse(RunError{Message: "the ledger was written by a declarative schema; a versioned file set cannot take this database over"})
			return
		}
	}
	// A stored marker counts only once the replay recorded a file: a first replay that
	// failed before that leaves a database that may since have been filled by hand.
	initialReplay := empty || (led.initialReplay && len(led.rows) > 0)
	r.res.EmptyDatabase, r.res.InitialReplay = empty, initialReplay

	// Versioned checks against the ledger, adopted rows included.
	known := map[string]ledgerRow{}
	var refusals []RunError
	for _, row := range append(append([]ledgerRow{}, led.rows...), adopted...) {
		known[row.name] = row
		content, inSet := r.in.Files[row.name]
		switch {
		case !inSet && row.status == statusRunning:
			refusals = append(refusals, RunError{File: displayName(row.name),
				Message: "the file is partly applied; it cannot be removed from the set - restore it so the run can finish it"})
		case !inSet && displayName(row.name) != "":
			r.res.Notes = append(r.res.Notes, Finding{Rule: noteMissing, File: row.name,
				Message: "the ledger records this file and the set no longer has it; its changes stay in the database"})
		case inSet && row.status == statusApplied && Checksum(content) != row.checksum:
			refusals = append(refusals, RunError{File: row.name,
				Message: "the file's checksum differs from the one the ledger recorded when it was applied; an applied migration must never change"})
		}
	}

	var pending []pendingStep
	approvedSet := map[string]bool{}
	for _, n := range r.in.Approved {
		approvedSet[n] = true
	}
	for _, name := range SortedNames(r.in.Files) {
		row, ok := known[name]
		if ok && row.status == statusApplied {
			continue
		}
		rep, stmts := analyzeFile(name, r.in.Files[name])
		if rep.Refused {
			refusals = append(refusals, RunError{File: name, Message: "the file is refused: " + rep.Refusals[0].Message})
			continue
		}
		p := pendingStep{mig: migration{Name: name, Checksum: rep.Checksum, Transactional: rep.Transactional, Statements: stmts}, destructive: rep.Destructive}
		if ok {
			p.resumed, p.done, p.leftover = true, row.done, row.leftover
			switch {
			case rep.Transactional:
				refusals = append(refusals, RunError{File: name, Message: "the file is partly applied as txmode none; its txmode cannot change"})
				continue
			case row.checksum != rep.Checksum:
				if row.done > len(stmts) || statementsDigest(stmts[:row.done]) != row.digest {
					refusals = append(refusals, RunError{File: name, Message: "statements already applied in the file changed; only statements not yet run may change"})
					continue
				}
				p.newChecksum = true
			}
		}
		pending = append(pending, p)
		approved := initialReplay || r.approves(approvedSet, name, rep.Destructive)
		r.res.Pending = append(r.res.Pending, PendingStep{Name: name, Destructive: rep.Destructive, Approved: approved})
	}
	if len(refusals) > 0 {
		r.res.Pending = []PendingStep{}
		r.refuse(refusals...)
		return
	}
	for _, p := range r.res.Pending {
		if !p.Approved {
			r.res.Verdict = VerdictNeedsApproval
			r.logf("needs approval: %s is not approved; nothing was applied", p.Name)
		}
	}
	if r.res.Verdict == VerdictNeedsApproval {
		return
	}

	for _, row := range led.rows {
		r.expect[row.name] = true
	}
	markerSet := led.initialReplay
	if !led.exists || len(adopted) > 0 {
		if err := r.retry(ctx, "", true, func() (int, error) { return 0, r.initLedger(ctx, !led.exists, adopted, empty) }); err != nil {
			return
		}
		markerSet = empty && len(adopted) == 0
		if len(adopted) > 0 {
			adoption.Files = len(adopted)
			r.res.Adopted = adoption
			r.logf("adopted %d files as applied", len(adopted))
		}
	}

	if len(pending) == 0 {
		// A run with nothing to apply ends the replay only once it recorded a file; an
		// empty database keeps its marker for its first files.
		if markerSet && len(led.rows) > 0 {
			if err := r.retry(ctx, "", true, func() (int, error) { return 0, r.inTx(ctx, func() error { return r.clearMarker(ctx) }) }); err != nil {
				return
			}
		}
		r.res.Verdict = VerdictUpToDate
		r.logf("up to date: nothing to apply")
		return
	}
	for i, p := range pending {
		step := StepResult{Name: p.mig.Name, Checksum: p.mig.Checksum, Transactional: p.mig.Transactional,
			Destructive: p.destructive, Statements: len(p.mig.Statements), ResumedFrom: p.done}
		begin := time.Now()
		r.retries = 0
		clear := markerSet && i == len(pending)-1
		var err error
		if p.mig.Transactional {
			err = r.applyTransactional(ctx, p.mig, clear)
		} else {
			err = r.applyStepwise(ctx, p, clear)
		}
		step.DurationMs = time.Since(begin).Milliseconds()
		step.Retries = r.retries
		r.file, r.stmt = "", 0
		if err != nil {
			r.res.Pending = r.res.Pending[i:]
			return
		}
		r.res.Steps = append(r.res.Steps, step)
		r.logf("applied %s: %d statements in %dms", step.Name, step.Statements, step.DurationMs)
	}
	r.res.Pending = []PendingStep{}
	r.res.Verdict = VerdictApplied
}

// approves reports whether the run's approval rule, or the list of approved steps
// (approvedSet), approves the step name.
func (r *runner) approves(approvedSet map[string]bool, name string, destructive bool) bool {
	return r.in.Approval == ApproveAll || approvedSet[name] || (r.in.Approval == ApproveAdditiveOnly && !destructive)
}

// unit runs fn in a new session, so every unit starts from the same state whether the
// run before it was interrupted or not, and closes the session afterwards. The session
// must reach the server that holds the run's lock. Every session gets the run's
// lock_timeout and no statement_timeout or transaction_timeout, and records the role it
// started as, which creates and writes the ledger; a control session (planning, ledger,
// cleanup) also gets search_path pg_catalog, while a migration's session keeps the
// database's and role's defaults.
func (r *runner) unit(ctx context.Context, control bool, fn func() error) error {
	c, release, err := r.open(ctx)
	if err != nil {
		return err
	}
	defer release()
	r.pc = c
	defer r.rollback(ctx)
	id, err := serverIdentity(ctx, r.query)
	if err != nil {
		return err
	}
	if h := r.in.hooks; h != nil && h.unitServer != nil {
		id = h.unitServer(id)
	}
	if id != r.server {
		return ErrOtherServer
	}
	// A setting of its own, before any transaction: servers before 17 do not know it.
	var pgErr *pgconn.PgError
	if err := r.exec(ctx, `SET transaction_timeout = 0`); err != nil && !(errors.As(err, &pgErr) && pgErr.Code == "42704") {
		return err
	}
	if err := r.pinTimeouts(ctx, false); err != nil {
		return err
	}
	rows, err := r.query(ctx, `SELECT pg_catalog.quote_ident(CURRENT_USER::pg_catalog.text)`)
	if err != nil {
		return err
	}
	r.ledgerRole = rows[0][0]
	if control {
		if err := r.exec(ctx, `SELECT pg_catalog.set_config('search_path', 'pg_catalog', false)`); err != nil {
			return err
		}
	} else if r.decl != nil {
		// A declarative step creates functions in the order its generator chose, so a
		// body may name an object a later statement creates, as pg_dump's output may.
		if err := r.exec(ctx, `SELECT pg_catalog.set_config('check_function_bodies', 'off', false)`); err != nil {
			return err
		}
	}
	return fn()
}

// open opens the session of a unit. A server that refuses new sessions for now - too
// many connections (53300, also a role's or database's CONNECTION LIMIT) or not yet
// accepting them (57P03) - is asked again with the run's backoff, up to maxAttempts.
func (r *runner) open(ctx context.Context) (*pgconn.PgConn, func(), error) {
	for attempt := 1; ; attempt++ {
		c, release, err := r.connect(ctx)
		if err == nil {
			return c, release, nil
		}
		var pgErr *pgconn.PgError
		if ctx.Err() != nil || !errors.As(err, &pgErr) || (pgErr.Code != "53300" && pgErr.Code != "57P03") {
			return nil, nil, err
		}
		if attempt >= r.maxAttempts {
			return nil, nil, &sessionRefused{code: pgErr.Code, attempts: attempt}
		}
		wait := r.backoff(attempt)
		r.logf("the server refused a new session with SQLSTATE %s (attempt %d of %d); retrying in %s", pgErr.Code, attempt, r.maxAttempts, wait)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
}

// pinTimeouts sets lock_timeout to the run's value and statement_timeout to none, for
// the transaction (local) or the session, so a statement or a database or role default
// cannot change either for the next statement. The run's context bounds a statement.
func (r *runner) pinTimeouts(ctx context.Context, local bool) error {
	return r.setTimeouts(ctx, local, r.lockTimeout.Milliseconds(), 0)
}

// setTimeouts sets lock_timeout and statement_timeout, in milliseconds, for the
// transaction (local) or the session.
func (r *runner) setTimeouts(ctx context.Context, local bool, lockMs, stmtMs int64) error {
	return r.exec(ctx, `SELECT pg_catalog.set_config('lock_timeout', $1, $3::pg_catalog.bool), pg_catalog.set_config('statement_timeout', $2, $3::pg_catalog.bool)`,
		fmt.Sprintf("%dms", lockMs), fmt.Sprintf("%dms", stmtMs), fmt.Sprint(local))
}

// runStatement runs one migration statement with the timeouts pinned first: the run's,
// the statement's own where it has them (a declarative statement), and for a concurrent
// index statement a lock timeout of at least the run's concurrent lock timeout (the larger
// of that and its own), set for the transaction (inTx) or the session. After a statement
// that had other limits than the run's, the run's are set again, so they bound only that
// statement - not the next one, nor the runner's own SQL after it (the ledger write, the
// catalog hash, the COMMIT).
func (r *runner) runStatement(ctx context.Context, file string, k int, s Statement, inTx bool) error {
	lockMs := cmp.Or(s.lockTimeoutMs, r.lockTimeout.Milliseconds())
	long := concurrentIndex(s.tokens)
	if long {
		lockMs = max(s.lockTimeoutMs, r.concurrentLockTimeout.Milliseconds())
	}
	own := s.timeoutMs > 0 || s.lockTimeoutMs > 0 || long
	if own {
		if err := r.setTimeouts(ctx, inTx, lockMs, s.timeoutMs); err != nil {
			return err
		}
	} else if err := r.pinTimeouts(ctx, inTx); err != nil {
		return err
	}
	r.file, r.stmt = file, k+1
	defer func() { r.stmt = 0 }()
	start := time.Now()
	stop := func() {}
	if long {
		stop = r.whileRunning(file, k+1, lockMs)
	}
	_, _, err := execParams(ctx, r.pc, s.SQL) // the file's own statement: its errors are the file's
	stop()
	if err != nil {
		elapsed := time.Since(start)
		if long {
			// Its own statement timeout keeps its message; a lock wait is final.
			var limit *limitError
			if timeout := statementLimit(ctx, err, Statement{timeoutMs: s.timeoutMs}, elapsed); errors.As(timeout, &limit) {
				return timeout
			}
			return longWaitLimit(ctx, err, lockMs, elapsed)
		}
		return statementLimit(ctx, err, s, elapsed)
	}
	if own {
		return r.pinTimeouts(ctx, inTx)
	}
	return nil
}

// longWaitEvery is how often a concurrent index statement that is still running is
// reported after the first report; a package var so a test can shorten it.
var longWaitEvery = time.Minute

// whileRunning reports in the log, once the statement has run for the run's lock timeout
// and then every longWaitEvery, that statement stmt of file is still running, so a long
// wait for older transactions stays visible. The returned func stops the reports.
func (r *runner) whileRunning(file string, stmt int, lockMs int64) (stop func()) {
	start := time.Now()
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		t := time.NewTimer(r.lockTimeout)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				r.logf("%s statement %d is still running after %s; a concurrent index statement also waits for older transactions in the database to end, up to %s per wait",
					file, stmt, time.Since(start).Round(100*time.Millisecond), time.Duration(lockMs)*time.Millisecond)
				t.Reset(longWaitEvery)
			}
		}
	}()
	return func() { close(done); <-finished }
}

// guard locks file's ledger row in the current transaction and fails unless it is what
// this run expects: no row (status "") or the given status and statement counter.
// Anything else means another run moved it.
func (r *runner) guard(ctx context.Context, file, status string, done int) error {
	rows, err := r.query(ctx, `SELECT status, statements_done::pg_catalog.text FROM zentoris.schema_migrations
WHERE name OPERATOR(pg_catalog.=) $1::pg_catalog.text FOR UPDATE`, file)
	if err != nil {
		return err
	}
	got, want := "", ""
	if len(rows) > 0 {
		got = rows[0][0] + " " + rows[0][1]
	}
	if status != "" {
		want = fmt.Sprintf("%s %d", status, done)
	}
	if got != want {
		return runnerErrorf("the ledger row for %s changed after this run read it; another run is applying the file", file)
	}
	return nil
}

// harden makes the rest of the current transaction run as the role the unit's session
// started as (ledgerRole) with search_path pg_catalog, whatever the migration set.
func (r *runner) harden(ctx context.Context) error {
	for _, s := range []string{
		`SET LOCAL SESSION AUTHORIZATION DEFAULT`,
		`SET LOCAL ROLE ` + r.ledgerRole,
		`SELECT pg_catalog.set_config('search_path', 'pg_catalog', true)`,
	} {
		if err := r.exec(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

// adopt decides what an empty ledger starts from: rows to record as applied (adoption
// or baseline), or an empty database that replays every file. ok is false when the
// run was refused or failed.
func (r *runner) adopt(ctx context.Context) (rows []ledgerRow, adoption *AdoptionResult, empty, ok bool) {
	empty, err := databaseEmpty(ctx, r)
	if err != nil {
		r.fail(filterError(err, "", 0))
		return nil, nil, false, false
	}
	switch {
	case empty:
		// A brand-new database replays every file, whatever adopt or baseline say.
	case r.in.Baseline != "":
		for _, name := range SortedNames(r.in.Files) {
			if name <= r.in.Baseline {
				rows = append(rows, ledgerRow{name: name, checksum: Checksum(r.in.Files[name]), kind: kindBaseline, status: statusApplied})
			}
		}
		return rows, &AdoptionResult{Tool: "baseline", Baseline: r.in.Baseline}, false, true
	case r.in.Adopt != nil:
		names, found, err := readDbUpJournal(ctx, r, r.in.Adopt.Table)
		if err != nil {
			r.fail(filterError(err, "", 0))
			return nil, nil, false, false
		}
		if found {
			bad := 0
			for _, name := range names {
				switch _, inSet := r.in.Files[name]; {
				case checkName(name) != "":
					bad++
				case inSet:
					rows = append(rows, ledgerRow{name: name, checksum: Checksum(r.in.Files[name]), kind: kindAdopted, status: statusApplied})
				default:
					r.res.Notes = append(r.res.Notes, Finding{Rule: noteJournalExtra, File: name,
						Message: "the adopted journal records this file and the set does not have it"})
				}
			}
			if bad > 0 {
				r.res.Notes = append(r.res.Notes, Finding{Rule: noteJournalBadNames,
					Message: fmt.Sprintf("the adopted journal holds %d names that are not valid migration file names; they are ignored", bad)})
			}
			if len(rows) > 0 {
				return rows, &AdoptionResult{Tool: AdoptToolDbUp, Table: r.in.Adopt.Table}, false, true
			}
		}
	}
	if !empty {
		msg := "the database holds objects but the migration ledger is empty; name the journal of the tool that migrated it (adopt) or the last file it already has (baseline)"
		if r.in.Adopt != nil {
			msg = "the database holds objects, the migration ledger is empty and the adopted journal is missing or names none of the set's files"
		}
		r.refuse(RunError{Message: msg})
		return nil, nil, false, false
	}
	r.logf("empty database: every file is replayed")
	return nil, nil, true, true
}

// applyTransactional runs a transactional file and its ledger row in one transaction.
func (r *runner) applyTransactional(ctx context.Context, m migration, clearMarker bool) error {
	r.logf("applying %s (%d statements, one transaction)", m.Name, len(m.Statements))
	return r.retry(ctx, m.Name, false, func() (int, error) {
		if err := r.exec(ctx, "BEGIN"); err != nil {
			return 0, err
		}
		if err := r.guard(ctx, m.Name, "", 0); err != nil {
			return 0, err
		}
		for k, s := range m.Statements {
			if err := r.runStatement(ctx, m.Name, k, s, true); err != nil {
				return k + 1, err
			}
		}
		if err := r.ledgerWrite(ctx, m.Name, insertApplied, m.Name, m.Checksum, cmp.Or(r.kind, kindVersioned),
			fmt.Sprint(len(m.Statements)), statementsDigest(m.Statements), r.in.RunID); err != nil {
			return 0, err
		}
		if r.afterStep != nil {
			if err := r.afterStep(ctx, m); err != nil {
				return 0, err
			}
		}
		if clearMarker {
			if err := r.clearMarker(ctx); err != nil {
				return 0, err
			}
		}
		if err := r.commit(ctx); err != nil {
			return 0, err
		}
		r.expect[m.Name] = true
		return 0, r.unitDone(ctx, m.Name, len(m.Statements))
	})
}

// applyStepwise runs a txmode none file unit by unit, resuming after the statements
// already done.
func (r *runner) applyStepwise(ctx context.Context, p pendingStep, clearMarker bool) error {
	m, done, lo := p.mig, p.done, p.leftover
	ledgerTx := func(fn func() error) error {
		return r.retry(ctx, m.Name, true, func() (int, error) { return 0, r.inTx(ctx, fn) })
	}
	switch {
	case p.newChecksum:
		r.logf("resuming %s after statement %d of %d; its content changed after statement %d", m.Name, done, len(m.Statements), done)
		if err := ledgerTx(func() error {
			if err := r.guard(ctx, m.Name, statusRunning, done); err != nil {
				return err
			}
			return r.ledgerWrite(ctx, m.Name, setChecksum, m.Name, m.Checksum, r.in.RunID)
		}); err != nil {
			return err
		}
	case p.resumed:
		r.logf("resuming %s after statement %d of %d", m.Name, done, len(m.Statements))
	default:
		r.logf("applying %s (%d statements, txmode none)", m.Name, len(m.Statements))
		if err := ledgerTx(func() error {
			if err := r.guard(ctx, m.Name, "", 0); err != nil {
				return err
			}
			if err := r.ledgerWrite(ctx, m.Name, insertRunning, m.Name, m.Checksum, cmp.Or(r.kind, kindVersioned), statementsDigest(nil), r.in.RunID); err != nil {
				return err
			}
			return r.progress(ctx, m, 0)
		}); err != nil {
			return err
		}
		r.expect[m.Name] = true
	}
	stmts := m.Statements
	for done < len(stmts) {
		if stmts[done].RunsAlone {
			if err := r.runAlone(ctx, m, done, &lo); err != nil {
				return err
			}
			done++
			continue
		}
		end := done
		for end < len(stmts) && !stmts[end].RunsAlone {
			end++
		}
		from := done
		if lo != nil {
			if err := r.cleanup(ctx, m.Name, from, *lo); err != nil {
				r.fail(filterError(err, m.Name, 0))
				return err
			}
			lo = nil
		}
		if err := r.retry(ctx, m.Name, false, func() (int, error) {
			if err := r.exec(ctx, "BEGIN"); err != nil {
				return 0, err
			}
			if err := r.guard(ctx, m.Name, statusRunning, from); err != nil {
				return 0, err
			}
			for k := from; k < end; k++ {
				if err := r.runStatement(ctx, m.Name, k, stmts[k], true); err != nil {
					return k + 1, err
				}
			}
			if err := r.ledgerWrite(ctx, m.Name, setDone, m.Name, fmt.Sprint(end), statementsDigest(stmts[:end]), r.in.RunID); err != nil {
				return 0, err
			}
			if err := r.progress(ctx, m, end); err != nil {
				return 0, err
			}
			if err := r.commit(ctx); err != nil {
				return 0, err
			}
			return 0, r.unitDone(ctx, m.Name, end)
		}); err != nil {
			return err
		}
		done = end
	}
	return ledgerTx(func() error {
		if err := r.guard(ctx, m.Name, statusRunning, len(stmts)); err != nil {
			return err
		}
		if err := r.ledgerWrite(ctx, m.Name, setApplied, m.Name, r.in.RunID); err != nil {
			return err
		}
		if r.afterStep != nil {
			if err := r.afterStep(ctx, m); err != nil {
				return err
			}
		}
		if clearMarker {
			return r.clearMarker(ctx)
		}
		return nil
	})
}

// progress calls afterProgress, when set.
func (r *runner) progress(ctx context.Context, m migration, done int) error {
	if r.afterProgress == nil {
		return nil
	}
	return r.afterProgress(ctx, m, done)
}

// cleanup drops what statement k of file left, with a retry budget of its own, apart
// from the statement's. When it cannot, the result notes the index that remains and the
// error is returned; the caller decides what the run fails with.
func (r *runner) cleanup(ctx context.Context, file string, k int, lo leftover) error {
	if lo.target == "" {
		return nil // the statement builds no index on an existing table
	}
	r.logf("dropping INVALID indexes %s statement %d left", file, k+1)
	if _, err := r.attempts(ctx, file, true, func() (int, error) { return k + 1, r.dropLeftovers(ctx, file, k, lo) }); err != nil {
		r.noteIndexRemains(file, k)
		return err
	}
	return nil
}

// runAlone runs statement k of m outside any transaction, in a session of its own.
// Before each attempt it drops what an earlier attempt or run left and records the
// INVALID indexes and the statement's cleanup target; after a failure it drops the new
// INVALID indexes the statement created. A CREATE INDEX that names its index must leave
// it valid: an INVALID one (left by an interrupted build that IF NOT EXISTS then skipped)
// is dropped and the statement runs again, within the statement's attempts. After the
// last failed attempt the run makes one more cleanup pass, and notes an index it could
// not drop - the next run drops it.
func (r *runner) runAlone(ctx context.Context, m migration, k int, lo **leftover) error {
	s := m.Statements[k]
	_, _, _, only, _ := indexTarget(s)
	var lastErr error // the statement's error of the attempt before, if it failed
	for attempt := 1; ; attempt++ {
		if *lo != nil {
			if err := r.cleanup(ctx, m.Name, k, **lo); err != nil {
				// After the statement failed, its error is the run's; a cleanup that then
				// fails too is only the note cleanup added.
				if lastErr != nil {
					r.fail(filterError(lastErr, m.Name, k+1))
					return lastErr
				}
				r.fail(filterError(err, m.Name, 0))
				return err
			}
			*lo = nil
		}
		if err := r.checkLock(ctx); err != nil {
			r.fail(filterError(err, m.Name, 0))
			return err
		}
		var cur leftover
		var stmtErr error
		invalid := ""
		err := r.unit(ctx, false, func() error {
			target, err := r.cleanupTarget(ctx, s)
			if err != nil {
				return err
			}
			if err := r.inTx(ctx, func() error {
				if err := r.harden(ctx); err != nil {
					return err
				}
				if err := r.guard(ctx, m.Name, statusRunning, k); err != nil {
					return err
				}
				snap, err := r.invalidIndexes(ctx)
				if err != nil {
					return err
				}
				cur = leftover{snapshot: snap, target: target}
				return r.ledgerWrite(ctx, m.Name, setSnapshot, m.Name, snap, target, r.in.RunID)
			}); err != nil {
				return err
			}
			*lo = &cur
			if stmtErr = r.runStatement(ctx, m.Name, k, s, false); stmtErr != nil {
				return nil
			}
			if err := r.inTx(ctx, func() error {
				if err := r.harden(ctx); err != nil {
					return err
				}
				if !only {
					if invalid, err = r.invalidNamed(ctx, target); err != nil || invalid != "" {
						return err
					}
				}
				if err := r.guard(ctx, m.Name, statusRunning, k); err != nil {
					return err
				}
				if err := r.ledgerWrite(ctx, m.Name, setDone, m.Name, fmt.Sprint(k+1), statementsDigest(m.Statements[:k+1]), r.in.RunID); err != nil {
					return err
				}
				return r.progress(ctx, m, k+1)
			}); err != nil || invalid != "" {
				return err
			}
			*lo = nil
			return r.unitDone(ctx, m.Name, k+1)
		})
		switch {
		case err != nil:
			r.fail(filterError(err, m.Name, 0))
			return err
		case stmtErr == nil && invalid == "":
			return nil
		case stmtErr == nil:
			if attempt >= r.maxAttempts {
				err := runnerErrorf("the index statement %d builds is INVALID after %d attempts; the file is not applied", k+1, attempt)
				if r.unit(ctx, true, func() error { return r.dropIndex(ctx, invalid) }) != nil {
					r.noteIndexRemains(m.Name, k)
				}
				r.fail(filterError(err, m.Name, k+1))
				return err
			}
			r.logf("the index %s is INVALID after %s statement %d (attempt %d of %d); dropping it and running the statement again", invalid, m.Name, k+1, attempt, r.maxAttempts)
			if err := r.retry(ctx, m.Name, true, func() (int, error) { return k + 1, r.dropIndex(ctx, invalid) }); err != nil {
				r.noteIndexRemains(m.Name, k)
				return err
			}
			continue
		}
		if r.backoffAfter(ctx, stmtErr, attempt, m.Name, k+1) {
			lastErr = stmtErr
			continue
		}
		// One best-effort cleanup pass, so the failed run leaves no INVALID index behind.
		switch {
		case cur.target == "": // the statement builds no index on an existing table
			*lo = nil
		case r.unit(ctx, true, func() error { return r.dropLeftovers(ctx, m.Name, k, cur) }) == nil:
			*lo = nil
		default:
			r.noteIndexRemains(m.Name, k)
		}
		r.fail(filterError(stmtErr, m.Name, k+1))
		return stmtErr
	}
}

// noteIndexRemains reports that statement k of file may have left an INVALID index the
// run could not drop.
func (r *runner) noteIndexRemains(file string, k int) {
	r.res.Notes = append(r.res.Notes, Finding{Rule: noteInvalidIndex, File: file, Statement: k + 1,
		Message: "an INVALID index this statement left could not be dropped yet; the next run drops it"})
}

// unitDone calls the test hook after a unit committed. A hook that ends the session
// stands for the process dying right after the unit: the run stops there.
func (r *runner) unitDone(ctx context.Context, file string, done int) error {
	if r.afterUnit == nil {
		return nil
	}
	r.afterUnit(file, done, r.pc.PID())
	if err := r.exec(ctx, "SELECT 1"); err != nil {
		return runnerErrorf("the session ended after %s statement %d", file, done)
	}
	return nil
}

// retry runs one unit in a new session after checking the lock. A lock timeout
// (SQLSTATE 55P03) is retried with backoff up to maxAttempts; any other error, or the
// last timeout, fails the run; a hashMismatch is returned for the caller to report.
// unit returns the 1-based statement it failed on, or 0.
func (r *runner) retry(ctx context.Context, file string, control bool, unit func() (int, error)) error {
	stmt, err := r.attempts(ctx, file, control, unit)
	var mismatch *hashMismatch
	if err != nil && !errors.As(err, &mismatch) {
		r.fail(filterError(err, file, stmt))
	}
	return err
}

// attempts is retry without failing the run: it returns the last error and the
// statement it belongs to.
func (r *runner) attempts(ctx context.Context, file string, control bool, unit func() (int, error)) (int, error) {
	for attempt := 1; ; attempt++ {
		stmt, err := 0, r.checkLock(ctx)
		if err == nil {
			err = r.unit(ctx, control, func() error {
				var e error
				stmt, e = unit()
				return e
			})
		}
		if err == nil {
			return 0, nil
		}
		if r.backoffAfter(ctx, err, attempt, file, stmt) {
			continue
		}
		return stmt, err
	}
}

// rollback ends a transaction a failed unit left open.
func (r *runner) rollback(ctx context.Context) {
	if r.pc != nil && !r.pc.IsClosed() && r.pc.TxStatus() != 'I' {
		_ = r.exec(ctx, "ROLLBACK")
	}
}

// backoffAfter reports whether err is a lock timeout worth another attempt, after
// waiting the backoff.
func (r *runner) backoffAfter(ctx context.Context, err error, attempt int, file string, stmt int) bool {
	var pgErr *pgconn.PgError
	var final *finalWait
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" || attempt >= r.maxAttempts || errors.As(err, &final) {
		return false
	}
	r.retries++
	wait := r.backoff(attempt)
	where := cmp.Or(file, "the ledger")
	if stmt > 0 {
		where = fmt.Sprintf("%s statement %d", file, stmt)
	}
	r.logf("lock timeout in %s (attempt %d of %d); retrying in %s", where, attempt, r.maxAttempts, wait)
	if r.onLockTimeout != nil {
		r.onLockTimeout(file, attempt)
	}
	select {
	case <-time.After(wait):
		return true
	case <-ctx.Done():
		return false
	}
}

// inTx runs fn in a transaction and commits it once the run's lock is confirmed.
func (r *runner) inTx(ctx context.Context, fn func() error) error {
	if err := r.exec(ctx, "BEGIN"); err != nil {
		return err
	}
	if err := fn(); err != nil {
		r.rollback(ctx)
		return err
	}
	if err := r.commit(ctx); err != nil {
		r.rollback(ctx)
		return err
	}
	return nil
}

// commit commits the current transaction after checking, right before, that the run
// still holds its lock: a run that lost it commits nothing more.
func (r *runner) commit(ctx context.Context) error {
	if err := r.checkLock(ctx); err != nil {
		return err
	}
	return r.exec(ctx, "COMMIT")
}

// exec runs one statement through the extended query protocol (Parse, Bind, Describe,
// Execute, Sync), which never falls back to the simple protocol: a text holding two
// commands is refused by the server. Parameters are sent as text.
// Its errors are the runner's own (runnerSQL).
func (r *runner) exec(ctx context.Context, sql string, args ...string) error {
	_, _, err := execParams(ctx, r.pc, sql, args...)
	return runnerSQL(err)
}

// query runs one statement like exec and returns its rows as text.
func (r *runner) query(ctx context.Context, sql string, args ...string) ([][]string, error) {
	rows, _, err := execParams(ctx, r.pc, sql, args...)
	return rows, runnerSQL(err)
}

func execParams(ctx context.Context, c *pgconn.PgConn, sql string, args ...string) ([][]string, int64, error) {
	params := make([][]byte, len(args))
	for i, a := range args {
		params[i] = []byte(a)
	}
	res := c.ExecParams(ctx, sql, params, nil, nil, nil).Read()
	if res.Err != nil && ctx.Err() != nil {
		// The context watcher cancelled the statement on the server; the run's own
		// deadline or cancellation is the cause, not the query_canceled it reports.
		return nil, 0, fmt.Errorf("%w: %w", ctx.Err(), res.Err)
	}
	if res.Err != nil {
		return nil, 0, res.Err
	}
	rows := make([][]string, len(res.Rows))
	for i, row := range res.Rows {
		rows[i] = make([]string, len(row))
		for j, v := range row {
			rows[i][j] = string(v)
		}
	}
	return rows, res.CommandTag.RowsAffected(), nil
}
