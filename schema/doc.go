// Package schema connects to PostgreSQL and checks versioned SQL migration files.
//
// It is the one exported package of this module, so that other Go programs can use
// exactly the semantics `zentoris` uses. Before the module reaches v1.0.0 an exported
// identifier may change or be removed in any minor release, and every such change is
// called out in the release notes. See docs/decisions/0005-exported-schema-package.md for
// the full promise.
//
// Database access goes through database/sql with the pgx driver
// (github.com/jackc/pgx/v5/stdlib), so callers hold a plain *sql.DB. Open opens and checks
// a connection, Apply applies a versioned file set to it, ApplyDeclarative brings it to a
// version of a declarative schema by stored steps, each verified against a reference
// schema built on a scratch database of the same server, and HashCatalog computes the
// canonical catalog hash of its namespaces; everything else in this package is pure and
// touches neither a database nor the network.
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
// ("-- atlas:txmode none" is accepted as the same). The header is the leading lines that
// are blank or start with --, after one optional byte order mark; the first other line,
// a block comment included, ends it. Such a file runs
// statement by statement; see Statement.RunsAlone. Its statements should be safe to run
// again, because a retry after a failure repeats them.
//
// # Checks
//
// AnalyzeFile checks one file and CompileVersioned checks a whole set against the set it
// follows (its parent). Every check reads parsed statements, never raw text: a keyword in
// a comment, a string or a dollar-quoted body never counts. Each finding carries a stable
// rule id, in one of four groups.
//
// Refusals - the set cannot be accepted as written: syntax, file-name (never echoed in a
// report), file-content, file-too-large, txmode-value, header-character,
// non-transactional-statement (a statement PostgreSQL never runs in a transaction block,
// in a transactional file; the message names the directive that fixes it),
// transaction-control, psql-meta-command, copy-from-stdin, standard-conforming-strings,
// session-setting (a session-level setting in a txmode none file, whose every statement
// starts in a fresh session), and for a set: order (a new file sorts before a parent
// file), changed (a parent file's checksum differs) and limits (MaxFiles, MaxTotalBytes).
//
// Destructive changes - the file deletes data or may rewrite it: drop-table, drop-schema,
// drop-column, truncate, delete-without-where, update-without-where, column-type-change,
// drop-materialized-view, drop-sequence, drop-extension, drop-database, drop-owned,
// drop-cascade, merge-update-or-delete, type-attribute-change and do-block (a DO block's
// body is not checked, so it counts). The classification reads statements, not the code
// they call, so it does not catch every way to lose data; the README lists what it does
// not flag.
//
// Hazards - warnings for statements that hold a lock the application may wait on:
// create-index-locks, drop-index-locks, reindex-locks, constraint-validation-locks,
// constraint-index-locks, column-type-rewrite, set-not-null-scan, table-rewrite,
// refresh-locks and explicit-lock. They are skipped for a table created earlier in the
// same file.
//
// Lint - other warnings: not-rerunnable (in a txmode none file), directive-not-in-header,
// empty-file, opaque-body, temp-table-in-txmode-none, enum-value-used-in-transaction and,
// for a set, removed (a parent file missing from the set).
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
// "files" is the version's whole set; "parentFileDigests" is optional. The report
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
// never exceeds MaxReportBytes.
//
// # Applying
//
// Apply applies the pending files of a set, one step per file, and keeps its ledger in
// the target database, in the zentoris schema; a migration must not change it.
//
// A database holds one schema: one versioned file set or one declarative schema. The
// ledger and the run lock are the same for every run on the database, so two file sets
// applied to it would mix their files in one ledger, and two declarative schemas, even on
// different Namespaces, would overwrite each other's baseline.
//
// The handle must come from Open: a run opens sessions of its own from the connection
// settings of the handle, so hooks of a handle built another way (such as a
// per-connection password hook) do not reach them. One open connection of the handle is
// enough. The run lock is a session advisory lock, so a run needs a direct session to
// PostgreSQL: behind a transaction-mode pooler the run is refused, and the lock may stay
// on the pooled server connection, so later runs wait until their deadline. Every
// session must reach the server holding the lock; one that reaches another server (a
// connection setting naming several hosts, say) refuses or fails the run.
//
// Every unit of work - a transactional file, and in a txmode none file each group of
// statements that share a transaction and each statement that runs alone - gets a fresh
// session, so no setting carries from one unit to the next. Every statement runs with a
// short lock_timeout that a file cannot change, and a lock timeout is retried with
// backoff a bounded number of times; the run's context is its only other time limit. A
// concurrent index statement (CREATE INDEX CONCURRENTLY, REINDEX ... CONCURRENTLY, DROP
// INDEX CONCURRENTLY) waits for every older transaction in the database, so it runs
// under a longer lock timeout of ten minutes for each wait, and fails without another
// attempt when a wait runs out.
//
// A transactional file and its ledger row commit together. A txmode none file resumes
// after the last statement it recorded; it may change only in the statements it has not
// run. A ledger file whose checksum changed refuses the run.
//
// An empty ledger can adopt a DbUp journal or a baseline file; without either, only an
// empty database is migrated, by replaying every file. Pending steps are applied only
// when the approval rule or the approved step list allows every one of them, except
// during the initial replay, which lasts from the run that found the database empty
// until a run ends applied.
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
// No error, result or log line carries text the server wrote; see RunError, and
// ErrOtherServer for the one refusal that can clear on a retry.
//
// # The canonical catalog hash
//
// HashCatalog returns a canonical hash of the schema in a database's namespaces: two
// databases holding the same schema hash equal however their objects were created. See
// HashCatalog for what it covers and CatalogHashAlgorithm for its versioning.
//
// # Declarative schemas
//
// ApplyDeclarative brings a database to a version of a declarative schema by running the
// steps stored when its versions were published, deciding from the schema the database's
// ledger recorded where in the version lineage it is, and verifying every step against
// the version's reference schema: its declared schema replayed on a scratch database of
// the same server. It shares Apply's ledger, lock, sessions, retries, approval rule and
// error filtering; see ApplyDeclarative. Its input (DeclarativeInput) as JSON, with one
// entry per version:
//
//	{
//	  "target": "<ref>",
//	  "namespaces": ["public"],
//	  "versions": [
//	    {"ref": "<ref>", "parent": "<ref>",
//	     "declaredHash": {"algorithm": "<id>", "digest": "<digest>"},
//	     "declared": ["CREATE TABLE ...", "CREATE INDEX ..."],
//	     "step": [{"sql": "ALTER TABLE ...", "timeoutMs": 0, "lockTimeoutMs": 0}]}
//	  ],
//	  "createScript": [{"sql": "CREATE TABLE ..."}],
//	  "approval": "all | additive-only | none",
//	  "approved": ["<ref>"],
//	  "runId": "<id>"
//	}
//
// A version is identified by its declared hash, which the run compares but never
// computes, and carries no catalog hash: the catalog hash of a version is a fact of each
// database, which the run records there and reports. "declared" is required for the
// target, for every version whose step the run applies and for the parent of such a step
// that cannot run in one transaction; sending it for the version "recorded" last reported
// for the database and every version after it, up to the target, always suffices. Its
// statements replay before any approval, so they may only be CREATE, ALTER, COMMENT,
// GRANT and REVOKE of objects in the owned namespaces, an unqualified name being in
// public, and a materialized view replays WITH NO DATA (appended, or replacing WITH
// DATA), since whether it is populated is not in the hash; a role, database, tablespace,
// setting, data or a query refuses the input before the run connects. CREATE EXTENSION
// may create only btree_gin, btree_gist, citext, cube, dict_int, fuzzystrmatch, hstore,
// intarray, isn, lo, ltree, pg_trgm, pgcrypto, plpgsql, seg, tablefunc, tsm_system_rows,
// tsm_system_time, unaccent and uuid-ossp, the extensions PostgreSQL ships marked trusted
// but tcn, and vector, which is not marked trusted, so only a role allowed to create it
// (a superuser, or a managed service's admin role) can replay it. The server runs a
// declared function while it creates a generated column, an index expression or
// predicate, a partition key or bound, a column ADD COLUMN adds with a default (its own
// or its domain's), an added CHECK constraint or ALTER COLUMN ... TYPE ... USING (not for
// a CHECK or default in CREATE TABLE, SET DEFAULT, a domain, a view or a materialized
// view WITH NO DATA). So the statements replay in one transaction that is rolled back
// after the reference is read, the run's lock_timeout and a statement_timeout of a minute
// set again before each, and after each the pinned settings, both limits and role
// checked: a role, another database's settings or a grant such a function makes is
// undone. CREATE INDEX CONCURRENTLY replays as CREATE INDEX, another statement that
// cannot run in a transaction refuses the input, and an enum label a statement adds
// cannot be used by a later one. What is left is availability: such a function can cancel
// or terminate the sessions of the roles whose privileges the run's role has (the
// database owner's) before any approval, as an additive step applied without approval
// can; under a superuser, or a member of a superuser role it can SET ROLE to, it can also
// reach the server's files and programs, and such a run logs a warning saying so. The
// Result adds "lineage" (where the database was found), "recorded" (each version whose
// catalog hash the run found or recorded on the database), for drift "drift", and for a
// schema that does not match a reference schema "mismatch" (the same shape as "drift",
// its baseline the reference's version):
//
//	"lineage": {"live": {"algorithm": 1, "serverMajor": 17, "digest": "sha256:<hex>"},
//	            "match": "target | ancestor | descendant | diverged | none | empty | resuming",
//	            "version": "<ref>", "forkPoint": "<ref>"},
//	"recorded": [{"version": "<ref>",
//	              "catalogHash": {"algorithm": 1, "serverMajor": 17, "digest": "sha256:<hex>"}}],
//	"drift": {"baseline": "<ref>", "step": "<ref>", "statementsDone": 1,
//	          "changes": [{"change": "added", "category": "table", "object": "public.extra"}],
//	          "omitted": 0}
//
// An error a caller may act on carries a "code": "step-mismatch" (CodeStepMismatch),
// "no-createdb" (CodeNoCreateDB), "declared-failed" (CodeDeclaredFailed) or
// "declared-missing" (CodeDeclaredMissing, whose "file" names the version to send
// "declared" for), "not-owner-member" (CodeNotOwnerMember), "scratch-no-connect"
// (CodeScratchNoConnect), "scratch-rejected" (CodeScratchRejected) or "setup-mismatch"
// (CodeSetupMismatch), each with the verdict refused, besides "other-server"
// (CodeOtherServer). A declared statement that waits longer than the run's lock_timeout
// on the scratch database fails the run without a code; running again may succeed. One
// that runs longer than its minute is refused with "declared-failed".
package schema
