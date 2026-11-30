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
// a connection. Applying migrations is added in a later release; everything else in this
// package is pure and touches neither a database nor the network.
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
//   - order (set): a file not in the parent sorts before a parent file.
//   - changed (set): a parent file whose checksum differs.
//   - limits (set): more than MaxFiles files or MaxTotalBytes bytes.
//
// Destructive changes - the file deletes data or may rewrite it: drop-table, drop-schema,
// drop-column (ALTER TABLE ... DROP [COLUMN]), truncate, delete-without-where (a DELETE
// with no WHERE at its own level, including inside a WITH), column-type-change. A
// statement alone does not show a column's previous type, so whether a type change
// narrows it cannot be decided; every ALTER COLUMN ... TYPE counts as destructive.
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
// contents no rule sees) and enum-value-used-in-transaction (in a transactional file, a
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
package schema
