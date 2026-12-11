# 0007 - Declarative steps are verified against a reference built on the database's own server

- Status: Accepted
- Date: 2026-12-10

## Context

`schema.ApplyDeclarative` ([0005](0005-exported-schema-package.md)) runs the stored steps of
a declarative schema and records a step only when the database then has the version's
canonical catalog hash (`HashCatalog`). Until now every version in its input carried that
hash, computed once when the version was published, on some other PostgreSQL server.

A catalog hash is a property of one server as much as of the schema: the same DDL renders
differently under another major version, another owner, or other session defaults, and a
hash computed elsewhere can only be compared, never explained. The run also needs the
target's hash before it applies anything, to adopt a database whose ledger is empty.

## Decision

1. **A version is identified by its declared hash, not by a catalog hash.**
   `DeclarativeVersion.Hash` (a `CatalogHash`) is replaced by `DeclaredHash`
   (`{"algorithm", "digest"}`), which the run compares but never computes: two versions
   with the same declared hash have the same schema. Each version may also carry
   `Declared`, its declared schema as a list of statements in dependency order; it is
   required for the target and for every version whose step the run applies.
   `DeclarativeInput.TargetCatalog` is removed: the target's rows now come from its
   reference. `DeclarativeInput` gains JSON tags, so its encoding is the documented shape.

2. **The reference is built on a scratch database of the same server.** Before the first
   statement of a run touches the database, the run creates a database named
   `zentoris_scratch_<database OID>_<12 lowercase hex digits>` from `template0` with the
   database's encoding and locale, replays the version's declared schema statement by
   statement, reads its catalog hash and drops it. A run first removes any scratch
   database of its own database an earlier run left: only a name of exactly that pattern,
   owned by the database's owner as the run creates it; the OID in the name keeps it away
   from other databases' runs on the same server. The run's role needs `CREATEDB`. Nothing is built
   when nothing is pending.

3. **Each step commits only when it matches its reference.** The step runs in one
   transaction (when its statements allow), the run reads the catalog hash inside it and
   commits only when it equals the reference's; otherwise it rolls back.

4. **Settings are pinned.** Every migration session of a declarative run and every replay
   runs with `search_path = public`, `TimeZone = UTC`, `DateStyle = 'ISO, MDY'` and
   `check_function_bodies = off`, so the database's and role's defaults cannot make the
   step and its reference resolve names or read constants differently.

5. **Where the database is comes from what it recorded.** The ledger table
   `zentoris.schema_catalog` already records the version a database is at and its
   catalog hash there. The run places the database on the lineage from that version
   (and versions sharing its declared hash), checks each step's parent against the
   recorded hash, and shows drift against the recorded rows. With no record, the database
   is compared with the target's reference only. A record read on another PostgreSQL major
   (the server was upgraded) cannot be compared with a hash read now: the run builds the
   recorded version's reference on this server, records the database again at that
   version when it has the reference's hash, and refuses with the difference otherwise.

6. **A declared schema holds object DDL only.** The replay runs before any step is
   approved, as the run's role, on the database's server, so the run does not trust the
   input: a declared statement may only be `CREATE`, `ALTER`, `COMMENT`, `GRANT` or
   `REVOKE` of an object in the owned namespaces (an unqualified name is in `public`, the
   pinned `search_path`). Databases, roles, tablespaces, `ALTER SYSTEM`, settings,
   transaction control, `COPY`, `DO`, `CALL`, `LOAD`, data statements, anything the
   destructive rules match and `CREATE TABLE ... AS` (whose query would run) refuse the
   input before the run connects. A materialized view is replayed `WITH NO DATA`: the
   run appends it, or turns an explicit `WITH DATA` into it, so its query does not run
   on the scratch database; the catalog hash does not read whether a view is populated,
   so the step's populated view has the reference's hash.
   `CREATE EXTENSION` may create only an extension PostgreSQL ships marked trusted that
   keeps to its database: `btree_gin`, `btree_gist`, `citext`, `cube`, `dict_int`,
   `fuzzystrmatch`, `hstore`, `intarray`, `isn`, `lo`, `ltree`, `pg_trgm`, `pgcrypto`,
   `plpgsql`, `seg`, `tablefunc`, `tsm_system_rows`, `tsm_system_time`, `unaccent` and
   `uuid-ossp` (not `tcn`, which sends notifications), and `vector` (pgvector), whose
   types the platform's schemas use; any other (`dblink`, `postgres_fdw`, `file_fdw`,
   `adminpack`, an untrusted language, `postgis`) refuses the input. `vector` is not
   marked trusted, so only a role allowed to create it (a superuser, or a managed
   service's admin role) can replay a declared schema that creates it; a database owner
   without that right is refused with `declared-failed`, naming the extension.

   A check of the text cannot see into a function, and an immutable function may call a
   volatile one. The server runs a function while it creates an object for a generated
   column, an index expression or predicate, a partition key, a `LIST` or `RANGE`
   partition bound, a column `ALTER TABLE ... ADD COLUMN` adds with a default (its own
   or its domain's), `ALTER TABLE ... ADD CONSTRAINT ... CHECK` and `ALTER COLUMN ...
   TYPE ... USING`; it does not for a `CHECK` or a default in `CREATE TABLE`, `SET
   DEFAULT`, a domain's `CHECK` or default as such, a view or a materialized view
   `WITH NO DATA`. So the replay runs in one transaction, the reference is read inside
   it, and it is rolled back: a role, another database's settings or a grant such a
   function makes is undone. `CREATE INDEX CONCURRENTLY` replays as `CREATE INDEX` (the
   same index); another statement that cannot run in a transaction refuses the input,
   and an enum label `ALTER TYPE ... ADD VALUE` adds cannot be used by a later declared
   statement. Before each replayed statement the run sets its `lock_timeout` and a
   `statement_timeout` of one minute again, since a function can change them for the
   rest of the transaction, and after each it checks that the pinned settings, both
   limits and `role` still hold, refusing with `declared-failed` otherwise.

   The risk left is availability: during the reference build, which comes before any
   approval, such a function can cancel or terminate the sessions of any role whose
   privileges the run's role has (the database owner's, the application's when it is
   the same role), which no rollback undoes. An additive step the run applies without
   approval has the same exposure. A run whose role is a superuser also lets such a
   function reach the server's files and programs (`COPY ... TO PROGRAM`), as any step
   it applies could, and so does a role that is a member of a superuser role, since such
   a function can `SET ROLE` to it; run as the database owner, a member of no superuser
   role. A run whose role is a superuser or a member of one logs a warning saying so,
   and goes on.

7. **The result reports the catalog hash per version.** `Result.Recorded` lists each
   version whose catalog hash the run found or recorded on the database. New
   `RunError.Code` values, each with the verdict `refused`: `step-mismatch` (a step did not
   produce its reference; a transactional step was rolled back), `no-createdb`,
   `not-owner-member`, `scratch-no-connect` (`CONNECT` on the scratch database is
   denied), `scratch-rejected` (`pg_hba.conf` or authentication rejects the connection),
   `declared-missing`, `declared-failed` (a declared statement failed on the scratch
   database) and `setup-mismatch`. The replay runs under the run's `lock_timeout`; a
   declared statement that waits longer fails the run, which may be run again; one that
   runs longer than a minute is refused with `declared-failed`.

The input change, old and new:

```text
version (before)                         version (after)
{"ref", "parent",                        {"ref", "parent",
 "hash": {"algorithm", "serverMajor",     "declaredHash": {"algorithm", "digest"},
          "digest"},                      "declared": ["<statement>", ...],
 "step": [...]}                           "step": [...]}

input (before)                           input (after)
TargetCatalog (rows of the target)       removed
```

## Consequences

- A breaking change of the exported API under 0005's pre-1.0 promise: it needs a minor
  release and a release-notes entry.
- A run that applies a step costs one scratch database per distinct declared schema it
  verifies (CREATE DATABASE, a replay and a catalog read); a run with nothing pending
  costs nothing extra.
- A role without `CREATEDB`, one that is not a member of the database's owner (the
  scratch database is created with that owner, so owners render alike), or a server that
  does not admit the role to the scratch database, cannot apply steps; there is no
  fallback that verifies in place.
- The scratch database gets the database's `ALTER DATABASE ... SET` defaults and those of
  `ALTER ROLE <run's role> IN DATABASE ... SET`, copied `FROM CURRENT`; one the run's
  role may not set is logged and left out.
- A server-setup difference the copy does not cover (objects copied from `template1`
  into an owned namespace, a changed run role) shows as a mismatch: the result's
  `mismatch` lists the rows that differ from the reference, and before a step that cannot
  run in one transaction the run builds the parent's reference too and refuses with
  `setup-mismatch` instead of starting the step.
- A step that cannot run in one transaction is still verified, but a mismatch leaves it
  partly applied, as before.
- The reference replay runs the declared DDL on the database's server as the run's role,
  so a declared statement that does work at creation costs that work there, at most a
  minute a statement.
- A database of the scratch name pattern owned by another role (one an earlier run
  created as itself, before scratch databases took the database's owner) is not
  removed; each run logs the names of those it finds.
