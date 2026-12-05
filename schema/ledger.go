package schema

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// advisoryLockKey is the session advisory lock a run holds for its whole length:
// "zentoris" in ASCII. Advisory locks are per database, so runs against different
// databases of one server do not wait for each other.
const advisoryLockKey int64 = 0x7a656e746f726973

// Ledger row kinds: how a row came to be.
const (
	// kindVersioned: a file this package applied.
	kindVersioned = "versioned"
	// kindAdopted: a file taken over from another tool's journal.
	kindAdopted = "adopted"
	// kindBaseline: a file at or before the baseline, recorded without running.
	kindBaseline = "baseline"
)

// Ledger statuses.
const (
	statusApplied = "applied"
	statusRunning = "running"
)

// ledgerDDL creates the ledger. A file is recorded once: a transactional file with
// status applied in the transaction that ran it; a txmode none file first as running
// with the number of statements done and a digest of their texts, then applied.
// invalid_indexes_before holds the INVALID indexes that existed before the statement
// now running alone and cleanup_target the table it builds an index on (and the index
// name it gives), so that a later attempt, or a later run, can drop the ones it left. schema_state
// holds one row; initial_replay is true from an empty database's first run until a run
// ends applied. A change to these tables must keep reading the rows earlier versions
// wrote.
var ledgerDDL = []string{
	`CREATE SCHEMA IF NOT EXISTS zentoris`,
	`CREATE TABLE IF NOT EXISTS zentoris.schema_migrations (
	name text PRIMARY KEY,
	checksum text NOT NULL,
	kind text NOT NULL,
	status text NOT NULL CHECK (status IN ('applied', 'running')),
	statements_done integer NOT NULL DEFAULT 0,
	statements_digest text,
	applied_at timestamptz,
	run_id text NOT NULL,
	invalid_indexes_before oid[],
	cleanup_target text
)`,
	`CREATE TABLE IF NOT EXISTS zentoris.schema_state (
	initial_replay boolean NOT NULL
)`,
}

const (
	insertApplied = `INSERT INTO zentoris.schema_migrations (name, checksum, kind, status, statements_done, statements_digest, applied_at, run_id)
VALUES ($1, $2, $3, 'applied', $4::pg_catalog.int4, $5, pg_catalog.now(), $6)`
	insertRunning = `INSERT INTO zentoris.schema_migrations (name, checksum, kind, status, statements_done, statements_digest, run_id)
VALUES ($1, $2, $3, 'running', 0, $4, $5)`
	setChecksum = `UPDATE zentoris.schema_migrations SET checksum = $2, run_id = $3 WHERE name = $1 AND status = 'running'`
	setSnapshot = `UPDATE zentoris.schema_migrations SET invalid_indexes_before = $2::pg_catalog.oid[], cleanup_target = $3, run_id = $4 WHERE name = $1 AND status = 'running'`
	setDone     = `UPDATE zentoris.schema_migrations SET statements_done = $2::pg_catalog.int4, statements_digest = $3, invalid_indexes_before = NULL, cleanup_target = NULL, run_id = $4
WHERE name = $1 AND status = 'running'`
	setApplied = `UPDATE zentoris.schema_migrations SET status = 'applied', applied_at = pg_catalog.now(), invalid_indexes_before = NULL, cleanup_target = NULL, run_id = $2
WHERE name = $1 AND status = 'running'`
)

// statementsDigest is "sha256:" and the hex SHA-256 of the statements' texts in order,
// each followed by a NUL byte (a migration file never holds one).
func statementsDigest(stmts []Statement) string {
	h := sha256.New()
	for _, s := range stmts {
		h.Write([]byte(s.SQL))
		h.Write([]byte{0})
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// ledgerRow is one row of the ledger.
type ledgerRow struct {
	name, checksum, kind, status string
	done                         int
	digest                       string
	leftover                     *leftover // nil when no statement running alone was interrupted

}

// leftover is what a statement running alone may leave behind: the INVALID indexes
// before it ran (an oid[] literal) and its cleanup target ("<table oid>:<index name>",
// the name empty when the statement gives none; empty when it builds no index).
type leftover struct {
	snapshot, target string
}

type ledger struct {
	exists        bool
	initialReplay bool
	rows          []ledgerRow
}

func readLedger(ctx context.Context, r *runner) (ledger, error) {
	rows, err := r.query(ctx, `SELECT pg_catalog.to_regclass('zentoris.schema_migrations') IS NOT NULL,
	pg_catalog.to_regclass('zentoris.schema_state') IS NOT NULL`)
	if err != nil {
		return ledger{}, err
	}
	if rows[0][0] != "t" {
		return ledger{}, nil
	}
	led := ledger{exists: true}
	if rows[0][1] == "t" {
		state, err := r.query(ctx, `SELECT pg_catalog.count(*) FILTER (WHERE initial_replay) FROM zentoris.schema_state`)
		if err != nil {
			return ledger{}, err
		}
		led.initialReplay = state[0][0] != "0"
	}
	rows, err = r.query(ctx, `SELECT name, checksum, kind, status, statements_done,
	coalesce(statements_digest, ''), coalesce(invalid_indexes_before::pg_catalog.text, ''), coalesce(cleanup_target, '')
FROM zentoris.schema_migrations ORDER BY name`)
	if err != nil {
		return ledger{}, err
	}
	for _, row := range rows {
		done, err := strconv.Atoi(row[4])
		if err != nil {
			return ledger{}, runnerErrorf("the ledger holds an unreadable statement counter")
		}
		lr := ledgerRow{name: row[0], checksum: row[1], kind: row[2], status: row[3], done: done, digest: row[5]}
		if row[6] != "" {
			lr.leftover = &leftover{snapshot: row[6], target: row[7]}
		}
		led.rows = append(led.rows, lr)
	}
	return led, nil
}

// initLedger creates the ledger when it is missing and records adopted rows, in one
// transaction, so an adoption is either complete or absent. For an empty database it
// checks again, inside that transaction, that the database is still empty. The ledger is
// created as the role the session started as, the role that later writes it. The
// initial-replay marker is set when the database is empty and cleared when files are
// adopted.
func (r *runner) initLedger(ctx context.Context, create bool, rows []ledgerRow, empty bool) error {
	err := r.inTx(ctx, func() error {
		if err := r.harden(ctx); err != nil {
			return err
		}
		if empty {
			still, err := databaseEmpty(ctx, r)
			if err != nil {
				return err
			}
			if !still {
				return runnerErrorf("the database stopped being empty while the run started; run again")
			}
		}
		if create {
			for _, ddl := range ledgerDDL {
				if err := r.exec(ctx, ddl); err != nil {
					return err
				}
			}
			if err := r.exec(ctx, `INSERT INTO zentoris.schema_state (initial_replay) VALUES ($1::pg_catalog.bool)`, fmt.Sprint(empty)); err != nil {
				return err
			}
		} else if len(rows) > 0 {
			if err := r.clearMarker(ctx); err != nil {
				return err
			}
		}
		for _, row := range rows {
			if err := r.ledgerWrite(ctx, row.name, insertApplied, row.name, row.checksum, row.kind, "0", "", r.in.RunID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Only after the commit: a retried attempt must not expect rows it has not written.
	for _, row := range rows {
		r.expect[row.name] = true
	}
	return nil
}

// clearMarker ends the initial replay; it runs in the transaction of the last ledger
// write of a run that ends applied, or of an adoption.
func (r *runner) clearMarker(ctx context.Context) error {
	return r.exec(ctx, `UPDATE zentoris.schema_state SET initial_replay = false`)
}

// ledgerWrite runs one ledger statement inside the current transaction, as the role the
// unit's session started as and with search_path set to pg_catalog, whatever the
// migration in the same transaction set. It fails unless the statement touched exactly one row and every row
// the run expects is still in the ledger (a migration must not change it).
//
// Deferred constraints are checked first, under the migration's own settings, as they
// would be at COMMIT; nothing the ledger write does is deferred.
func (r *runner) ledgerWrite(ctx context.Context, file, sql string, args ...string) error {
	// A deferred constraint that fails here is the file's own error, not the runner's.
	if _, _, err := execParams(ctx, r.pc, `SET CONSTRAINTS ALL IMMEDIATE`); err != nil {
		return err
	}
	if err := r.harden(ctx); err != nil {
		return err
	}
	_, n, err := execParams(ctx, r.pc, sql, args...)
	if err != nil {
		return runnerSQL(err)
	}
	if n != 1 {
		return runnerErrorf("the ledger row for %s was removed or changed during the run; a migration must not change zentoris.schema_migrations", file)
	}
	return r.checkLedger(ctx, file)
}

// checkLedger fails when a ledger row the run expects, or the row of file, is gone.
func (r *runner) checkLedger(ctx context.Context, file string) error {
	names := []string{}
	for n := range r.expect {
		if n != file {
			names = append(names, n)
		}
	}
	names = append(names, file)
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = `"` + n + `"` // names are valid migration names: no quote or backslash
	}
	rows, err := r.query(ctx, `SELECT pg_catalog.count(*) FROM zentoris.schema_migrations WHERE name = ANY ($1::pg_catalog.text[])`,
		"{"+strings.Join(quoted, ",")+"}")
	if err != nil {
		return err
	}
	if rows[0][0] != fmt.Sprint(len(names)) {
		return runnerErrorf("rows of the ledger disappeared during the run; a migration must not change zentoris.schema_migrations")
	}
	return nil
}

// readDbUpJournal reads the distinct script names of a DbUp journal table. found is
// false when the table does not exist.
func readDbUpJournal(ctx context.Context, r *runner, table string) (names []string, found bool, err error) {
	schema, name, _ := splitTable(table)
	quoted := pgx.Identifier{schema, name}.Sanitize()
	rows, err := r.query(ctx, `SELECT pg_catalog.to_regclass($1) IS NOT NULL`, quoted)
	if err != nil {
		return nil, false, err
	}
	if rows[0][0] != "t" {
		return nil, false, nil
	}
	rows, err = r.query(ctx, `SELECT DISTINCT scriptname::pg_catalog.text FROM `+quoted+` ORDER BY 1`)
	if err != nil {
		return nil, true, err
	}
	for _, row := range rows {
		names = append(names, row[0])
	}
	return names, true, nil
}

// userNamespace filters out the system namespaces and the ledger's own.
const userNamespace = `n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast', 'zentoris')
	AND n.nspname NOT LIKE 'pg\_temp\_%' AND n.nspname NOT LIKE 'pg\_toast\_temp\_%'`

// notExtensionMember filters out objects an extension owns.
func notExtensionMember(catalog, oid string) string {
	return fmt.Sprintf(`NOT EXISTS (SELECT 1 FROM pg_catalog.pg_depend d WHERE d.classid = 'pg_catalog.%s'::pg_catalog.regclass AND d.objid = %s AND d.deptype = 'e')`, catalog, oid)
}

// relationOwner is the relation a pg_class row c hangs off without being an extension
// member of its own: the table of an index, and the table whose column owns a sequence
// (serial or identity). Toast tables live in pg_toast, which userNamespace excludes.
// Any other relation stands for itself.
const relationOwner = `CASE c.relkind
		WHEN 'i' THEN (SELECT x.indrelid FROM pg_catalog.pg_index x WHERE x.indexrelid OPERATOR(pg_catalog.=) c.oid)
		WHEN 'I' THEN (SELECT x.indrelid FROM pg_catalog.pg_index x WHERE x.indexrelid OPERATOR(pg_catalog.=) c.oid)
		WHEN 'S' THEN coalesce((SELECT o.refobjid FROM pg_catalog.pg_depend o
			WHERE o.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass AND o.objid OPERATOR(pg_catalog.=) c.oid
				AND o.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass AND o.refobjsubid OPERATOR(pg_catalog.>) 0
				AND o.deptype IN ('a', 'i') LIMIT 1), c.oid)
		ELSE c.oid END`

// databaseEmptyQuery is true when the database holds nothing of its own: no relation,
// routine or free-standing type in a user namespace and no schema other than public.
// Objects an extension owns do not count, nor does an installed extension itself, nor an
// index or owned sequence of a relation an extension owns (an extension's table brings
// its primary key, which is not an extension member of its own); everything else does,
// because wrongly calling a database empty replays every file onto it.
var databaseEmptyQuery = `SELECT NOT EXISTS (
	SELECT 1 FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
	WHERE ` + userNamespace + ` AND ` + notExtensionMember("pg_class", "c.oid") + `
		AND ` + notExtensionMember("pg_class", relationOwner) + `
	UNION ALL
	SELECT 1 FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
	WHERE ` + userNamespace + ` AND ` + notExtensionMember("pg_proc", "p.oid") + `
	UNION ALL
	SELECT 1 FROM pg_catalog.pg_type t JOIN pg_catalog.pg_namespace n ON n.oid = t.typnamespace
	WHERE ` + userNamespace + ` AND t.typrelid = 0 AND t.typcategory <> 'A' AND ` + notExtensionMember("pg_type", "t.oid") + `
	UNION ALL
	SELECT 1 FROM pg_catalog.pg_namespace n WHERE ` + userNamespace + ` AND n.nspname <> 'public' AND ` + notExtensionMember("pg_namespace", "n.oid") + `
)`

func databaseEmpty(ctx context.Context, r *runner) (bool, error) {
	rows, err := r.query(ctx, databaseEmptyQuery)
	if err != nil {
		return false, err
	}
	return rows[0][0] == "t", nil
}

// invalidIndexWhere selects the INVALID indexes of user namespaces.
const invalidIndexWhere = `FROM pg_catalog.pg_index i JOIN pg_catalog.pg_class c ON c.oid = i.indexrelid JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE NOT i.indisvalid AND n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
	AND n.nspname NOT LIKE 'pg\_temp\_%' AND n.nspname NOT LIKE 'pg\_toast\_temp\_%'`

// invalidIndexes returns the oids of the INVALID indexes as an oid[] literal.
func (r *runner) invalidIndexes(ctx context.Context) (string, error) {
	rows, err := r.query(ctx, `SELECT coalesce(pg_catalog.array_agg(i.indexrelid ORDER BY i.indexrelid), '{}')::pg_catalog.text `+invalidIndexWhere)
	if err != nil {
		return "", err
	}
	return rows[0][0], nil
}

// indexTarget reads what a statement that runs alone may leave as an INVALID index:
// the table it builds on, as a qualified name, and the index name when it gives one
// (CREATE [UNIQUE] INDEX [CONCURRENTLY] [IF NOT EXISTS] name ON [ONLY] table; only is set
// for ON ONLY, whose index stays INVALID by design until its partitions have theirs).
// For REINDEX ... INDEX the table is found from the index (byIndex). ok is false for a
// statement that builds no index.
func indexTarget(s Statement) (table []string, index string, byIndex, only, ok bool) {
	w := words(s.tokens)
	i := 0
	switch {
	case w.up(0) == "CREATE":
		i = w.skip(1, "UNIQUE")
		if w.up(i) != "INDEX" {
			return nil, "", false, false, false
		}
		i = w.skip(i+1, "CONCURRENTLY")
		if w.seq(i, "IF", "NOT", "EXISTS") {
			i += 3
		}
		if w.up(i) != "ON" {
			name, next := w.name(i)
			if name == "" || strings.Contains(name, "\x00") {
				return nil, "", false, false, false
			}
			index, i = name, next
		}
		if w.up(i) != "ON" {
			return nil, "", false, false, false
		}
		only = w.up(i+1) == "ONLY"
		i = w.skip(i+1, "ONLY")
	case w.up(0) == "REINDEX":
		i = w.skipParens(1)
		switch w.up(i) {
		case "INDEX":
			byIndex = true
		case "TABLE":
		default:
			return nil, "", false, false, false
		}
		i = w.skip(i+1, "CONCURRENTLY")
	default:
		return nil, "", false, false, false
	}
	name, _ := w.name(i)
	if name == "" {
		return nil, "", false, false, false
	}
	return strings.Split(name, "\x00"), index, byIndex, only, true
}

// cleanupTarget resolves, in the session that runs it and before it runs, the cleanup
// target of a statement that runs alone: "<table oid>:<index name>", or "" when it
// builds no index on an existing table.
func (r *runner) cleanupTarget(ctx context.Context, s Statement) (string, error) {
	table, index, byIndex, _, ok := indexTarget(s)
	if !ok {
		return "", nil
	}
	resolve := `SELECT coalesce(pg_catalog.to_regclass($1)::pg_catalog.oid, 0)::pg_catalog.text`
	if byIndex {
		resolve = `SELECT coalesce((SELECT indrelid FROM pg_catalog.pg_index WHERE indexrelid OPERATOR(pg_catalog.=) pg_catalog.to_regclass($1)::pg_catalog.oid), 0)::pg_catalog.text`
	}
	rows, err := r.query(ctx, resolve, pgx.Identifier(table).Sanitize())
	if err != nil {
		return "", err
	}
	if rows[0][0] == "0" {
		return "", nil
	}
	return rows[0][0] + ":" + index, nil
}

// invalidNamed returns the qualified name of the index a cleanup target names when that
// index is INVALID and on the target's table, or "". The index is looked up in its
// table's schema, where CREATE INDEX puts it. The caller has set search_path to pg_catalog.
func (r *runner) invalidNamed(ctx context.Context, target string) (string, error) {
	oid, index, _ := strings.Cut(target, ":")
	if oid == "" || index == "" {
		return "", nil
	}
	rows, err := r.query(ctx, `SELECT pg_catalog.format('%I.%I', n.nspname, c.relname) FROM pg_catalog.pg_class c
	JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace JOIN pg_catalog.pg_index i ON i.indexrelid = c.oid
WHERE c.relname = $2 AND NOT i.indisvalid AND i.indrelid = $1::pg_catalog.oid
	AND c.relnamespace = (SELECT t.relnamespace FROM pg_catalog.pg_class t WHERE t.oid = $1::pg_catalog.oid)`, oid, index)
	if err != nil || len(rows) == 0 {
		return "", err
	}
	return rows[0][0], nil
}

// dropLeftovers drops the INVALID indexes that statement k of file left since the
// snapshot: those on the table of its cleanup target and, when the target names its
// index, only that one. Each goes with DROP INDEX CONCURRENTLY, outside any transaction,
// in a session whose search_path is pg_catalog.
func (r *runner) dropLeftovers(ctx context.Context, file string, k int, lo leftover) error {
	oid, index, _ := strings.Cut(lo.target, ":")
	if oid == "" {
		return nil
	}
	rows, err := r.query(ctx, `SELECT pg_catalog.format('%I.%I', n.nspname, c.relname) `+invalidIndexWhere+`
	AND NOT (i.indexrelid = ANY ($1::pg_catalog.oid[])) AND i.indrelid = $2::pg_catalog.oid AND ($3 = '' OR c.relname = $3)
	ORDER BY i.indexrelid`, lo.snapshot, oid, index)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := r.dropIndex(ctx, row[0]); err != nil {
			return err
		}
		r.logf("dropped the INVALID index %s left by %s statement %d", row[0], file, k+1)
	}
	return nil
}

// dropIndex drops one index concurrently, under the run's concurrent lock timeout (see
// ApplyInput.ConcurrentLockTimeout), and sets the run's lock timeout again after it;
// qualified is already quoted.
func (r *runner) dropIndex(ctx context.Context, qualified string) error {
	lockMs := r.concurrentLockTimeout.Milliseconds()
	if err := r.setTimeouts(ctx, false, lockMs, 0); err != nil {
		return err
	}
	start := time.Now()
	if err := r.exec(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+qualified); err != nil {
		return longWaitLimit(ctx, err, lockMs, time.Since(start))
	}
	return r.pinTimeouts(ctx, false)
}
