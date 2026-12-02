# 0005 - An exported `schema` package for applying SQL migrations to PostgreSQL

- Status: Accepted
- Date: 2026-11-30

## Context

`zentoris` is gaining support for a database whose schema is described by versioned SQL
migration files: an ordered set of `*.sql` files, each applied once to a PostgreSQL database,
with a record of which ones have run. The same logic - splitting files into statements,
applying them in order and recording the result - is useful outside the `zentoris` binary,
for example in a small program that applies the same migrations from a container.

Until now every package in this module lives under `internal/`, so nothing in it is a Go API
anyone else can import. Putting the migration logic under `internal/` too would force every
other consumer to copy it, and two copies of migration semantics drift.

## Decision

**A new top-level package, `github.com/zentoris-labs/ztr-cli/schema`, exported on purpose.**

1. **Why exported.** Applying migrations is the part of the CLI that other programs need to
   reproduce exactly. One importable implementation means "what `zentoris` does" and "what
   another program does" are the same code at a pinned version, not two readings of a spec.
   Everything else (commands, auth, config, the API client) stays in `internal/`.

2. **The versioning promise.** The package is versioned with the module's tags (currently
   `v0.x`). Before `v1.0.0`:
   - Any exported identifier in `schema` may change or be removed in a **minor** release
     (`v0.N` -> `v0.N+1`). Each such change is listed in that release's notes.
   - A **patch** release (`v0.N.x`) does not change the exported API in an incompatible way.
   - Importers should pin an exact version.
   - Nothing under `internal/` is promised at all.
   Normal Go module semver rules apply from `v1.0.0` on.

3. **The driver.** Database access is `database/sql` with the pgx driver
   (`github.com/jackc/pgx/v5/stdlib`). Callers and the package exchange a plain `*sql.DB`,
   which keeps the API free of driver types and lets other code that already speaks
   `database/sql` share a connection. pgx is a maintained, pure-Go PostgreSQL driver and needs
   no cgo, so the CLI keeps building as a static binary.

   A database is named by a **URL** only (`postgres://` or `postgresql://`); libpq key=value
   connection strings are not accepted. A URL may carry a password, so errors never quote
   it. Reserved characters in the password and in a socket path must be percent-encoded:
   `@` is accepted only as the single separator before the host, because a second `@`, or
   one in the path, query or fragment, is what an unencoded `/`, `?`, `#` or `@` in a
   password produces. Such a URL, or one that does not parse, is rejected with a fixed
   error. A connection the server refuses (a failed password, a database that does not
   exist) is reported by its SQLSTATE and condition name only, never the server's text,
   which can echo names and is localized. Any other connection failure (a refused dial, a
   TLS failure) returns the driver's message as plain text (not a wrapped driver error,
   except that a cancelled or expired context is wrapped). That message can echo the user,
   database and query-parameter names and values the caller chose, never the password.

4. **Its tests need a real PostgreSQL - a deliberate exception.** The rest of this repository
   fakes the network with an in-process `httptest` server. Migration behavior (transactions,
   locks, what PostgreSQL accepts) cannot be faked credibly, so the `schema` package's
   integration tests connect to a real database named by `ZENTORIS_TEST_DATABASE_URL`:
   - Unset: those tests **skip**, so `go test ./...` still works on a machine without a
     database.
   - Set: they **must pass**; a set but unreachable URL fails the test rather than skipping.
   - Unset while `CI=true`: they **fail**, so a CI job that lost its database cannot pass by
     skipping.
   - CI sets it to a throwaway `postgres` service container in the job that runs `go test`.
   - It is a test-only variable, not a setting of the CLI, and is not documented as one.

## Consequences

- The module gains its first public Go API and its first database dependency (pgx and its
  small set of transitive modules), checked by `govulncheck` in CI like everything else.
- A breaking change to `schema` needs a minor version bump and a release-notes entry; changes
  confined to `internal/` do not.
- Running the full test suite locally needs a PostgreSQL to cover `schema`, for example
  `docker run --rm -e POSTGRES_PASSWORD=<any> -p 5432:5432 postgres:17` with
  `ZENTORIS_TEST_DATABASE_URL=postgres://postgres:<any>@localhost:5432/postgres?sslmode=disable`.
- The package opens a connection, checks migration files, applies them (Apply) and
  computes the canonical catalog hash of a database's namespaces (HashCatalog), all
  under the promise above. The hash names an object owner that is the database owner as
  "database owner", but names the role that default privileges apply to by its name. No
  declared schema can set default privileges yet; before one can, that role is
  normalised the same way, so a schema loaded by the database owner keeps hashing alike
  in every database it owns. Apply holds its advisory lock on one connection of the handle
  and runs migrations on sessions it opens itself with the same connection settings, so
  one open connection is enough and the handle's pool limit does not bound a run's
  connections; hooks of a handle not built by Open (such as a per-connection password
  hook) do not reach those sessions. It needs a direct session connection: behind a
  transaction-mode pooler the lock check refuses the run, but the session lock may stay
  on the pooled server connection, so later runs wait until their deadline. Its
  integration tests create a throwaway database, and sometimes a role, per test, and one
  makes a table a member of an installed extension, so the test role must be a superuser
  (the `postgres` superuser of the container above is one).
- The package also applies a declarative schema (ApplyDeclarative, with DeclarativeInput,
  DeclarativeVersion and LineageResult) and reads a namespace set's canonical rows
  (ReadCatalog, returning a StoredCatalog), under the same promise. Result gains
  `lineage` and `drift` (DriftResult, DriftChange), and RunError gains `fix`; these fields
  are omitted when empty, so a result of Apply reads as before and ResultFormat stays 1.
  For a declarative run, an empty database is one whose owned namespaces hold no object
  and whose ledger is empty - the scope the catalog hash reads; objects in other
  namespaces do not stop the create script. The ledger's copy of the recorded schema
  (zentoris.schema_catalog) is writable by the role the runs use, so what a result shows
  from it is bounded (categories the hash reads only, a capped count, object name length
  and total size) rather than trusted.
