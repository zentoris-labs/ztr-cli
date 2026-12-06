# 0006 - `zentoris schema lint | apply`: the database URL and the adoption flags

- Status: Accepted
- Date: 2026-12-01

## Context

`zentoris schema lint` and `zentoris schema apply` put the exported `schema` package
([0005](0005-exported-schema-package.md)) on the command line, so a developer can check a
directory of versioned SQL migration files and apply it to a local database with exactly the
code other programs import - no login and no API call. `apply` needs a target database, and a
database that some other tool already migrated needs a way to say which files it already holds.
Each of those is a new flag, and one of them a new environment variable: public promises
([0001](0001-configuration-surface.md)).

## Decision

1. **The target database: `--database-url`, or `ZENTORIS_DATABASE_URL`.** A `postgres://` or
   `postgresql://` URL, as `schema.Open` accepts it. The flag wins over the environment
   variable. It earns an environment variable because it is set once per shell or injected
   into a CI job, and because a URL typed on a command line lands in shell history and process
   listings while an environment variable does not.

2. **The URL is never printed.** It usually carries a password. It is therefore resolved
   inside the command rather than used as the flag's default, so `--help` cannot show it; it
   never appears in the output, and the errors `schema.Open` returns never quote it. A
   blank `--database-url` falls back to the environment variable. The `schema` commands
   take no positional arguments and report a malformed flag without quoting it, so a URL
   typed without its flag, or with a mistyped one, is not echoed back either.

3. **Adoption mirrors the definition, nothing more.** `--adopt-dbup-table <schema>.<table>` is
   the definition's `adopt` (`{"tool": "dbup", "table": ...}`); `--baseline <file>` is the
   baseline, a file NAME from `--dir` (a value with a path separator is refused). The two
   exclude each other. DbUp is the only tool `adopt` supports, so the flag names it instead
   of taking a tool argument; another tool would get its own flag.

4. **Destructive files need `--allow-destructive`.** By default `apply` approves only
   additive files: a pending file that deletes or may rewrite data (as the compile report
   classifies it) ends the run as `needs-approval`, exits non-zero and names the file and
   the flag. `--allow-destructive` approves every pending file. The CLI can be pointed at
   any database, a production one included, so the safe choice is the default and the
   destructive one is spelled out. Two consequences are documented with the flag:
   - the run is all or nothing: when a destructive file is not allowed, no file is applied,
     not even the additive files sorting before it;
   - an empty database is replayed in full, destructive files included, without the flag -
     there is no data yet for a destructive file to lose.

5. **No other knobs.** No run id, parent set, timeout or output-format flag, and no flags
   for the user, password or database name: fields the URL leaves out come from the
   standard libpq `PG*` environment variables, as `schema.Open` reads them, so
   `--database-url postgres://localhost:5432` with `PGUSER`, `PGPASSWORD` and `PGDATABASE`
   set uses those. `lint` checks a
   set on its own (with no parent), so the rules that compare a set with the one it follows
   (a new file sorting before an older one, a changed older file) are not part of `lint`;
   `apply` refuses a changed file through its ledger instead.

6. **Output follows the rest of the CLI.** The compile report or the run's result is printed
   as indented JSON on stdout; `apply`'s progress lines go to stderr. `lint` exits non-zero
   when the set is refused, `apply` unless the verdict is `applied` or `up-to-date`.

## Consequences

- The public surface grows by `schema lint --dir`, `schema apply --dir --database-url
  --allow-destructive --adopt-dbup-table --baseline` and `ZENTORIS_DATABASE_URL`.
- A `--dir` without any `*.sql` file is an error for both commands, so a mistyped path
  cannot pass as an empty, accepted set.
- The command's integration tests, like the package's, need a real PostgreSQL named by
  `ZENTORIS_TEST_DATABASE_URL` and follow 0005's rules for it.
- Adding an approval flag or a parent set for `lint` later is additive; removing any of the
  flags above is a breaking change.
