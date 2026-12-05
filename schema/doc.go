// Package schema connects to PostgreSQL and checks versioned SQL migration files.
//
// It is the one exported package of this module, so that other Go programs can use
// exactly the semantics `zentoris` uses. Its API is not yet stable: before the module
// reaches v1.0.0 an exported identifier may change or be removed in any minor release,
// and every such change is called out in the release notes. See
// docs/decisions/0005-exported-schema-package.md for the full promise.
//
// Database access goes through database/sql with the pgx driver
// (github.com/jackc/pgx/v5/stdlib), so callers hold a plain *sql.DB. Open opens and checks
// a connection, Apply applies a versioned file set to it, ApplyDeclarative brings it to a
// version of a declarative schema by stored steps, and HashCatalog computes the canonical
// catalog hash of its namespaces; everything else in this package is pure and touches
// neither a database nor the network.
//
// # Migration files
//
// A versioned migration set is the *.sql files directly inside one directory (ReadDir),
// applied in byte-wise file-name order (SortedNames). Each file is literal SQL: nothing is
// substituted, and dollar-quoted bodies ($$ ... $$, $tag$ ... $tag$) pass through intact.
// Split splits a file into statements as PostgreSQL reads them.
//
// A file runs in one transaction unless its header says
//
//	-- zentoris:txmode none
//
// ("-- atlas:txmode none" is accepted as the same). The header is read line by line:
// after one leading byte order mark, the leading lines that are blank or start with --
// once surrounding whitespace is trimmed; the first other line, a block comment
// included, ends it. A header line counts as the directive when its words after the --
// are exactly those two. Such a file runs statement by
// statement; see Statement.RunsAlone. Its statements should be safe to run again,
// because a retry after a failure repeats them.
//
// # Checks
//
// AnalyzeFile checks one file and CompileVersioned checks a whole set against the set it
// follows (its parent). Every check reads parsed statements, never raw text: a keyword in
// a comment, a string or a dollar-quoted body never counts. The findings fall in four
// groups; each finding carries a stable rule id.
//
// Refusals - the set cannot be accepted as written:
//   - syntax: an unterminated comment, string, quoted identifier or dollar quote, a
//     carriage return not followed by a line feed, a BEGIN ATOMIC body not closed by END
//     before the end of the file, or text other than a semicolon after the END of a
//     BEGIN ATOMIC body.
//   - file-name, file-content, file-too-large: a name not matching
//     ^[A-Za-z0-9_][A-Za-z0-9._-]*\.sql$ or over 255 bytes (never echoed in a report),
//     content that is not UTF-8 or holds a NUL byte, a file over MaxFileBytes.
//   - txmode-value: a txmode directive with a value other than none.
//   - header-character: a header holding non-ASCII whitespace or a second byte order
//     mark, which line readers could read differently.
//   - non-transactional-statement: in a transactional file, a statement PostgreSQL never
//     runs inside a transaction block: CREATE INDEX CONCURRENTLY, DROP INDEX
//     CONCURRENTLY, REINDEX ... CONCURRENTLY, REINDEX SCHEMA/DATABASE/SYSTEM, VACUUM,
//     CLUSTER without a table, CREATE/DROP DATABASE, CREATE/DROP TABLESPACE, ALTER SYSTEM,
//     ALTER DATABASE ... SET TABLESPACE, ALTER TABLE ... DETACH PARTITION ... CONCURRENTLY,
//     CREATE/DROP SUBSCRIPTION, DISCARD ALL.
//     The message names the directive that fixes it.
//   - transaction-control: BEGIN, COMMIT, ROLLBACK, SAVEPOINT and the like, in any file;
//     the runner owns transactions.
//   - psql-meta-command: a statement starting with a backslash, a psql client command.
//   - copy-from-stdin: COPY ... FROM STDIN, whose data would follow inline.
//   - standard-conforming-strings: SET, SET LOCAL, RESET, ALTER ... SET or set_config of
//     standard_conforming_strings, or any UPDATE of pg_settings; every file is read with
//     it on.
//   - session-setting: in a txmode none file, SET, SET SESSION, RESET, SET ROLE, SET
//     SESSION AUTHORIZATION, SET SESSION CHARACTERISTICS, or set_config whose third
//     argument is not the literal true. Every statement of such a file starts in a fresh
//     session, without the setting; schema-qualify names instead. SET LOCAL,
//     set_config(..., true), SET TRANSACTION and SET CONSTRAINTS stay allowed.
//   - order (set): a file not in the parent sorts before a parent file.
//   - changed (set): a parent file whose checksum differs.
//   - limits (set): more than MaxFiles files or MaxTotalBytes bytes.
//
// Destructive changes - the file deletes data or may rewrite it: drop-table, drop-schema,
// drop-column (ALTER TABLE ... DROP [COLUMN]), truncate, delete-without-where (a DELETE
// with no WHERE at its own level, including inside a WITH), column-type-change,
// drop-materialized-view, drop-sequence, drop-extension (its own tables go with it),
// drop-database, drop-owned, drop-cascade (a DROP of any other object, or an ALTER TABLE
// or ALTER DOMAIN ... DROP CONSTRAINT, WITH CASCADE, which drops what depends on it: each
// column of a dropped type or domain, a view that groups by a dropped primary key),
// update-without-where (an UPDATE command with no WHERE at its own level: in a WITH or
// after one, in the query of CREATE TABLE ... AS or CREATE MATERIALIZED VIEW, after
// EXPLAIN, with or without ANALYZE, and after PREPARE ... AS), merge-update-or-delete (a
// MERGE with an UPDATE or DELETE action or WHEN NOT MATCHED BY SOURCE, whatever its join
// condition), type-attribute-change (ALTER TYPE ... DROP ATTRIBUTE or ALTER ATTRIBUTE ...
// TYPE) and do-block (a DO block: its body is not checked, so it counts). A DELETE after
// EXPLAIN counts like the UPDATE. A statement alone does not show a column's previous
// type, so whether a type change narrows it cannot be decided; every ALTER COLUMN ... TYPE
// counts as destructive.
//
// The classification reads statements, not what they call, and it does not cover every
// way to lose data. These are not classified: a statement that runs code defined
// elsewhere (CALL, a SELECT of a function, EXECUTE of a statement prepared in another
// file, a trigger an INSERT fires); an UPDATE or DELETE that has a WHERE clause, however
// many rows it matches; INSERT ... ON CONFLICT DO UPDATE; ALTER SEQUENCE ... RESTART and
// setval; CREATE RULE (a DO INSTEAD NOTHING rule makes later writes vanish); and ALTER
// EXTENSION ... UPDATE, whose script is not visible. Review such statements yourself.
//
// Hazards - warnings for statements that hold a lock the application may wait on:
// create-index-locks, drop-index-locks, reindex-locks (no CONCURRENTLY),
// constraint-validation-locks (FOREIGN KEY or CHECK without NOT VALID),
// constraint-index-locks (PRIMARY KEY, UNIQUE or EXCLUDE without USING INDEX),
// column-type-rewrite, set-not-null-scan, table-rewrite (VACUUM FULL, CLUSTER, a STORED
// generated column), refresh-locks (REFRESH MATERIALIZED VIEW without CONCURRENTLY) and
// explicit-lock (LOCK). Index and ALTER TABLE hazards are skipped for a table created
// earlier in the same file, which nothing else can be using yet.
//
// Lint - other warnings: not-rerunnable (in a txmode none file, a CREATE without IF NOT
// EXISTS or OR REPLACE, a DROP without IF EXISTS, an INSERT without ON CONFLICT, ADD
// COLUMN / DROP COLUMN / DROP CONSTRAINT without their IF [NOT] EXISTS, ADD CONSTRAINT,
// RENAME, ADD VALUE without IF NOT EXISTS), directive-not-in-header, empty-file and, for
// a set, removed (a parent file missing from the set), opaque-body (a DO block, whose
// contents no rule sees), temp-table-in-txmode-none (a CREATE TEMP TABLE in a txmode
// none file: every unit starts in a fresh session, so the table does not reach the next
// unit) and enum-value-used-in-transaction (in a transactional file, a
// statement other than another ADD VALUE whose string constant equals a label an earlier
// ALTER TYPE ... ADD VALUE of the same file added: PostgreSQL refuses to use a new label
// before it commits, but the string may be unrelated, so this only warns).
//
// # The compile entry
//
// Compile is the entry a separate process runs: one JSON request on stdin, one JSON
// report on stdout, no network and no database. The request (VersionedInput):
//
//	{
//	  "files": {"<name>.sql": "<content>", ...},
//	  "parentFileDigests": {"<name>.sql": "sha256:<hex>", ...}
//	}
//
// "files" is the version's whole set; "parentFileDigests" is optional. A repeated key,
// a file name over 255 bytes or an invalid parent name makes the request unusable. The report
// (Report, format 1), with every list present and empty rather than null:
//
//	{
//	  "format": 1,
//	  "type": "versioned",
//	  "accepted": false,
//	  "files": [
//	    {
//	      "name": "<name>.sql",
//	      "checksum": "sha256:<hex>",
//	      "new": true,
//	      "transactional": true,
//	      "statements": 2,
//	      "refused": true,
//	      "destructive": false,
//	      "refusals": [{"rule": "...", "statement": 1, "line": 3, "message": "..."}],
//	      "destructiveChanges": [],
//	      "hazards": [],
//	      "lint": []
//	    }
//	  ],
//	  "refusals": [{"rule": "order", "file": "<name>.sql", "message": "..."}],
//	  "lint": [],
//	  "omittedFindings": 0
//	}
//
// "files" is in apply order. "statement" and "line" are 1-based and omitted for a
// finding about a whole file; "file" appears only in the set-level lists. Messages never
// quote the SQL. At most 1000 findings are kept, refusals first; "omittedFindings" counts
// the rest, while "accepted", "refused" and "destructive" stay exact; the whole report
// never exceeds MaxReportBytes. A refused set is a
// normal report; Compile returns an error, and writes nothing, only for an unusable
// request.
//
// # Applying
//
// Apply applies the pending files of a set, one step per file, and keeps its ledger in
// the target database: the table zentoris.schema_migrations (name, checksum, kind,
// status applied or running, statements_done, statements_digest, applied_at, run_id,
// cleanup_target) and the one-row table zentoris.schema_state. A migration must not
// change either; a ledger write that finds its row, or any row the run expects, gone
// fails the run.
//
// A database holds one schema: one versioned file set or one declarative schema. The
// ledger, the one-row zentoris.schema_catalog of a declarative run and the advisory
// lock's key are the same for every run on the database, so two file sets applied to it
// would mix their files in one ledger, and two declarative schemas, even on different
// Namespaces, would overwrite each other's baseline.
//
// A run holds one connection of the handle for its whole length, only for the session
// advisory lock that keeps runs on one database apart. It polls for the lock without
// waiting inside the server, so a waiting run holds no snapshot and no lock_timeout
// applies to it. The connection turns off idle_session_timeout and
// idle_in_transaction_session_timeout and is pinged while the run works; the run checks
// that it still holds the lock before every unit of work and right before every COMMIT,
// so a run that lost its lock commits nothing more. The lock needs a direct session to
// PostgreSQL: behind a transaction-mode pooler the check refuses the run, but the session
// lock may stay on the pooled server connection, so later runs wait until their
// deadline; connect directly instead.
//
// The migrations run on sessions the run opens itself, with the connection settings of
// the connection it took from the handle but outside its pool, so a handle limited to
// one open connection is enough, and the handle's pool limit does not bound a run's
// connections: a run uses one pooled connection and one session of its own at a time.
// Only a handle from Open is fully supported: hooks of a handle built another way
// (stdlib.OpenDB with OptionBeforeConnect and the like) are not applied to the run's own
// sessions. A
// server that refuses a new session for now (53300 too many connections, including a
// role's CONNECTION LIMIT, or 57P03 cannot connect now) is asked again with backoff a
// bounded number of times; then the run fails, and a later run resumes where it stopped.
// Every session must reach the server that holds the lock - the same system identifier
// and start time, or, when the role may not read the system identifier, the same start
// time, address and port - or the run is refused (before anything was applied) or fails; with several hosts in the connection
// settings a session could otherwise fall through to another server.
// Every unit of work - a transactional file, and in a txmode none file each group of
// statements that share a transaction and each statement that runs alone - gets a fresh
// session, so a role, search_path or other setting never carries from one unit to the
// next, and a resumed file behaves as one that was never interrupted. A unit's first
// transaction reads the file's ledger row FOR UPDATE and fails the run if it changed
// since the run read it. Every session turns transaction_timeout off (on servers that
// have it), and every statement runs with a short lock_timeout and statement_timeout 0,
// both set just before it, which a file, a role or a database setting cannot change; the run's context is its only time limit, and when it ends the
// running statement is cancelled on the server. A lock timeout is retried with backoff a
// bounded number of times. A concurrent index statement (CREATE INDEX CONCURRENTLY,
// REINDEX ... CONCURRENTLY, DROP INDEX CONCURRENTLY, and the run's own drop of an INVALID
// index) blocks no reads or writes while it waits, but must wait for every older
// transaction in the database, so it runs under a much longer lock_timeout,
// ApplyInput.ConcurrentLockTimeout (ten minutes by default) for each wait, is reported in
// the log while it keeps running, and fails without another attempt when a wait runs out.
// One statement may wait several times (for the table's writers, before it validates the
// index, for each older snapshot in turn), so only the context bounds its total time. Statements go through the extended query protocol, one
// command each. Ledger writes run after SET CONSTRAINTS ALL IMMEDIATE, so deferred
// triggers fire under the file's own settings, and then with search_path pg_catalog as
// the role the unit's session started as - which is also the role that creates the
// ledger - whatever role a migration switched to. An error in the runner's own SQL is
// reported with its SQLSTATE and a message, never with a position in the file.
//
// A transactional file and its ledger row commit together. A txmode none file records
// the statements it has run with a digest of their texts and resumes after the last
// one; it may change only in the statements it has not run yet, and it cannot be
// removed from the set while it is partly applied. INVALID indexes a failed statement
// left on its table are dropped, by the cleanup's own retries and once more after the
// final failure; when that is not possible the result says so and the next run drops
// them, as the ledger row names the statement's index. A CREATE INDEX that ends with its
// index INVALID (also an IF NOT EXISTS that found one) has it dropped and runs again
// within its attempts; the file never ends applied with it INVALID. A ledger file whose
// checksum changed refuses the run.
//
// An empty ledger can adopt a DbUp journal (which stores bare file names) or a baseline
// file; without either, only an empty database is migrated, by replaying every file. An
// empty database holds nothing but the public schema, installed extensions and their
// objects. Pending steps are applied only when the approval rule (all, additive-only,
// none) or the approved step list allows every one of them, except during the initial
// replay: from the run that found the database empty (with files or without) until a
// run ends applied, every pending file is applied without approval, including files
// added in the meantime. A replay that recorded no file in the ledger lasts only while
// the database is still empty, and adopting or baselining ends it.
//
// The run returns a Result (format 1), with every list present:
//
//	{
//	  "format": 1,
//	  "runId": "<id>",
//	  "verdict": "applied | up-to-date | needs-approval | refused | failed",
//	  "emptyDatabase": false,
//	  "initialReplay": false,
//	  "adopted": {"tool": "dbup", "table": "public.app_schemaversions", "files": 12},
//	  "steps": [{"name": "<name>.sql", "checksum": "sha256:<hex>", "transactional": true,
//	             "destructive": false, "statements": 3, "resumedFrom": 0, "retries": 0,
//	             "durationMs": 41}],
//	  "pending": [{"name": "<name>.sql", "destructive": true, "approved": false}],
//	  "notes": [{"rule": "missing", "file": "<name>.sql", "message": "..."}],
//	  "errors": [{"sqlstate": "23505", "condition": "unique_violation",
//	              "file": "<name>.sql", "statement": 2, "position": 15}],
//	  "durationMs": 57
//	}
//
// Errors, the Go error and every line written to ApplyInput.Log never carry text the
// server wrote, which can hold values read from rows in any SQLSTATE class: no message,
// DETAIL, HINT, CONTEXT or WHERE. A server error is reported by its SQLSTATE, its
// condition name, the file, the statement index and the position of the error within the
// statement; a NOTICE or WARNING by its severity and SQLSTATE. Only errors the runner
// itself raises carry a message.
//
// An error's "code" is a stable name for an error a caller may act on, and is omitted
// for any other. The only one is "other-server" (CodeOtherServer): a session of the run
// reached another server than the one holding the run's lock. It is the only refusal
// that can clear on a retry; every other refusal is deterministic. It may arrive with the
// verdict refused (while the run plans) or failed (in a later unit), so match it by
// errors.Is(err, ErrOtherServer) on the error Apply returns or on an entry of
// Result.Errors, or by the code - never by the verdict or the message text.
//
// # The canonical catalog hash
//
// HashCatalog reads the system catalogs of the namespaces a declarative schema owns
// (["public"] unless told otherwise; never zentoris) and returns a CatalogHash: a SHA-256
// digest of their canonical rows, the CatalogHashAlgorithm that produced it and the
// server's PostgreSQL major (14 to 17). Two databases holding the same schema hash equal
// however their objects were created: the hash ignores OIDs, catalog order, column order,
// data and the session's settings and locale, and names the database's owner, not its
// name, wherever it owns an object. Any other owner, and the identity of every object an
// extension holds in the namespaces, counts, so neither can hide a change. It is computed
// by any role that can connect, needs no superuser, and is compared only between
// databases of the same PostgreSQL major. A namespace that does not exist hashes as an
// empty one. Reads repeat until two agree, so concurrent DDL yields the hash of one
// state, not a mixture. A kind of object no database has yet adds nothing to the digest,
// so the covered kinds can grow without moving a stored hash; any other change to the
// algorithm raises its version.
//
// # Declarative schemas
//
// ApplyDeclarative applies a declarative schema from what was stored when its versions
// were published - per version its catalog hash, its parent and the step from the
// parent, plus the target's create script - and never compares schemas itself. It runs
// with Apply's lock, sessions, ledger, retries, approval rule and error filtering, and
// decides from the database's catalog hash: at the target nothing runs; at an ancestor
// the later steps run in order; at a descendant nothing runs and the result notes that
// the schema is ahead; at a version of another line the run is refused naming where
// the lines fork; at no version the run is refused as drift. An empty ledger adopts a
// database at the target or an ancestor by its hash and refuses any other; an empty
// database runs the create script. Empty means what the hash reads: the owned
// namespaces hold no relation, routine or type (an extension's members aside), no owned
// namespace other than public exists, and the ledger is empty; objects in other
// namespaces do not count. Before each step the run checks that the database is still at
// the step's parent. A read of the catalog that times out waiting for a lock - a view's
// definition locks its base tables - is retried with backoff like a statement, apart from
// the reads that wait for the catalog to stop changing, and fails as a lock timeout
// naming the read. A step is recorded only when the schema then has its version's
// hash, and the ledger keeps that hash and the rows it was computed from in
// zentoris.schema_catalog; a drifted database is reported (Result.Drift) as the objects
// whose rows differ from those, by category, never with a definition or comment text,
// and bounded in count and size whatever the stored rows hold. ReadCatalog returns the
// same rows (StoredCatalog); given the target's as DeclarativeInput.TargetCatalog, a
// refused first adoption shows the difference from them. A step that cannot run in one
// transaction runs statement by statement, records the schema each part left, and
// resumes by position only on that schema; a change made meanwhile refuses the run with
// the difference. Each stored statement (DeclarativeStatement) may carry its own
// statement and lock timeouts, in milliseconds; they bound only that statement - set
// for its transaction, or for its own session when it runs alone - and the run's apply
// to every other. A concurrent index statement (see Apply) waits under the larger of its
// own lock timeout and DeclarativeInput.ConcurrentLockTimeout, so a short one never cuts
// its wait for older transactions. A statement past its timeout fails its step (SQLSTATE
// 57014, the message naming the timeout); one past its lock timeout fails as a lock
// timeout, retried like any other except a concurrent index statement's, which is final. The limits are not part of a step's checksum, so a step
// resumes by position whatever its limits. A step whose statements all ran without
// producing its version's hash is refused, not failed: a transactional one is rolled
// back, any other stays partly applied, recorded as such, and every later run refuses it
// the same way until the owned namespaces have the version's schema (the step is then
// recorded) or its parent's again (the step then runs from its start). A global default
// privilege of the role the run's sessions start as refuses the run before anything
// else, each refusal carrying the statement that removes it (RunError.Fix). The Result
// adds "lineage" (where the database was found) and, for drift, "drift":
//
//	"lineage": {"live": {"algorithm": 1, "serverMajor": 17, "digest": "sha256:<hex>"},
//	            "match": "target | ancestor | descendant | diverged | none | empty | resuming",
//	            "version": "<ref>", "forkPoint": "<ref>"},
//	"drift": {"baseline": "<ref>", "step": "<ref>", "statementsDone": 1,
//	          "changes": [{"change": "added", "category": "table", "object": "public.extra"}],
//	          "omitted": 0}
//
// Steps are named by their version's ref and the create script "create:<ref>". The
// ledger of a database is either versioned or declarative: each run refuses the other's.
//
// Open reports a failed connection as a *ConnectError; match it with errors.As and read
// its SQLState and Condition rather than its text, which for a failure other than a
// server refusal keeps the driver's description of the attempt (never the password).
package schema
