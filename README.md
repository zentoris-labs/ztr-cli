# zentoris

The command-line interface for the [Zentoris](https://zentoris.com) platform. Sign in
once, then drive the platform API from your terminal or a CI pipeline.

The binary is named `zentoris`; `ztr` works as a short alias if you set one up.

## Install

### go install

Requires Go 1.26 or newer:

```bash
go install github.com/zentoris-labs/ztr-cli/cmd/zentoris@latest
```

This builds and installs a `zentoris` binary into `$(go env GOPATH)/bin`.

### Prebuilt binaries

Download the archive for your OS and architecture from the
[latest release](https://github.com/zentoris-labs/ztr-cli/releases/latest),
unpack it, and put the `zentoris` binary on your `PATH`.

### Short alias

```bash
alias ztr=zentoris
```

## Quick start

```bash
# sign in (opens a browser; see Authentication for headless machines)
zentoris auth login

# confirm which credential is active and where it is stored
zentoris auth status
```

## Authentication

`zentoris` resolves a bearer credential from a fixed precedence chain. Each method is
one source, so `zentoris auth status` reports which one would be used.

| # | Source               | Input                                          |
|---|----------------------|------------------------------------------------|
| 1 | token                | `--token` / `ZENTORIS_TOKEN` (a personal access token works) |
| 2 | login                | cached by `zentoris auth login`                |
| 3 | client-credentials   | `ZENTORIS_CLIENT_ID` / `ZENTORIS_CLIENT_SECRET` |
| 4 | oidc-federation      | a CI OIDC token (`ZENTORIS_OIDC_TOKEN` / file, or auto-fetched on GitHub Actions) + `ZENTORIS_TRUST_ID` |

### CI without a stored secret

In CI, prefer source 4 over a client id/secret: the runner mints a short-lived OIDC token
describing the job (repository, branch, workflow), and the CLI exchanges it (RFC 8693) for a
Zentoris token. Nothing long-lived is stored in the repository, and the resulting token is bound
to the trust it is exchanged under.

Set `ZENTORIS_TRUST_ID` to the id of that trust - the one you created on the service account this
job should act as. It selects the issuer, the audience, and the conditions the job's token must
match. It is an identifier, not a credential: on its own it grants nothing without a validly-signed
matching token, so it belongs in plain CI configuration rather than a secret store. The audience
the trust is created with must be the same one the runner requests (below).

On GitHub Actions the CLI fetches the OIDC token itself - grant the job `id-token: write`:

```yaml
permissions:
  id-token: write
  contents: read
steps:
  - uses: actions/checkout@v4
  - run: zentoris service publish -f infra/my-api.json --service-id "$MY_API_SERVICE_ID"
    env:
      ZENTORIS_DOMAIN: ${{ vars.ZENTORIS_DOMAIN }}
      ZENTORIS_TRUST_ID: ${{ vars.ZENTORIS_TRUST_ID }}
      MY_API_SERVICE_ID: ${{ vars.MY_API_SERVICE_ID }}
```

Any other CI works without vendor-specific code: hand the CLI the runner's OIDC token in
`ZENTORIS_OIDC_TOKEN` (or a path in `ZENTORIS_OIDC_TOKEN_FILE`) - e.g. GitLab `id_tokens` or
CircleCI's `$CIRCLE_OIDC_TOKEN`. Request it with your Zentoris auth base URL as the audience, and
set `ZENTORIS_TRUST_ID` the same way.

### `zentoris auth login`

Interactive sign-in mints a regular platform user session (the same session the web
console gets) and caches it for the active profile.

- **Loopback (default):** opens your browser to a `127.0.0.1` callback. No code to type.
- **Device flow (RFC 8628):** pass `--use-device-code`, or let the CLI auto-select it on an SSH
  session or a headless host with no local browser. It prints a code and a URL; you
  approve the request in any browser.

Credentials are stored in your OS keychain (macOS Keychain, Windows Credential Manager,
or the Linux Secret Service) when one is reachable, and in a `0600` file under `~/.zentoris`
otherwise. `zentoris auth status` names which store is in use.

### Profiles (multiple logins)

A **profile** is a named, separately-stored login - a free-form label you choose (like the AWS
CLI's profiles), not a fixed account id. Sign in under different profile names to keep several
logins side by side, then choose which one runs a command:

```bash
zentoris --profile work auth login                 # sign in; STORES the "work" login (does not switch to it)
zentoris auth switch work                           # make "work" the active profile
zentoris service list                               # runs as the active profile ("work")
zentoris --profile personal auth login --activate   # sign in as "personal" and switch, in one step
zentoris auth list                                  # show all profiles; "*" marks the active one
zentoris --profile work service list                # override for just this command
```

Everything - `auth login`, run commands, `auth logout` - resolves the profile the same way:
**`--profile` > `ZENTORIS_PROFILE` > the active profile**, and the active profile is always set,
starting as `default`. `auth login` is **passive**: it signs into that resolved profile but does
**not** change which one is active - so a bare `auth login` re-logs whichever profile you are
currently on, and `--profile X auth login` stores `X` without switching to it. Activation is a
deliberate step: `auth switch <profile>` (or `auth login --activate` to do both at once).

Each profile's credentials live under their own keychain entry / file, so
`zentoris --profile work auth logout` drops only that profile. `auth status` shows the active
profile, where its credentials are stored, and - when the sign-in token carried one - the account
identity behind it. Profiles apply to `auth login` sessions; a `--token`, client-credentials, or
CI-OIDC credential is a single identity and ignores the profile.

## Configuration

Every setting is a flag; the few worth setting once per shell (or injecting in CI) also have an
environment variable. Flags win over environment, which wins over the defaults.

| Setting  | Flag           | Env                | Default                          |
|----------|----------------|--------------------|----------------------------------|
| Domain   | `--domain`     | `ZENTORIS_DOMAIN`  | `zentoris.com`                   |
| Profile  | `--profile`    | `ZENTORIS_PROFILE` | `default`                        |
| Token    | `--token`      | `ZENTORIS_TOKEN`   | (unset)                          |
| Skip TLS | `--insecure`   | -                  | `false`                          |
| Database | `--database-url` (`schema apply`) | `ZENTORIS_DATABASE_URL` | (unset) |

The API and auth endpoints are derived from the base domain as `main.api.<domain>` and
`auth.api.<domain>` - `--domain` is the single knob that points the CLI at a deployment,
so there is no separate API and auth URL to set or keep in sync. The OAuth client id, login
scope, and tenant are fixed first-party constants, not settings.

The CLI emits indented JSON.

Client-credentials logins read `ZENTORIS_CLIENT_ID` / `ZENTORIS_CLIENT_SECRET` from the
environment, and CI federation reads `ZENTORIS_OIDC_TOKEN` / `ZENTORIS_OIDC_TOKEN_FILE` and
`ZENTORIS_TRUST_ID` (see Authentication). These are environment-only: they are set once in a
shell or a CI job, never typed at a prompt.

To reach a self-hosted or otherwise non-default deployment, point `--domain` at its base
domain (or set `ZENTORIS_DOMAIN`); both endpoints derive from it:

```bash
zentoris --domain your-deployment.example auth status
```

`--insecure` skips TLS verification and exists only for a self-signed local stack. Never
use it against a real deployment.

## Commands

```
zentoris
  auth
    login [--use-device-code] [--activate]   sign in (loopback or device flow); --activate also switches to it
    logout                drop stored credentials for the current profile
    status                show the active profile, credential source, and where it is stored
    list                  list logged-in profiles; "*" marks the active one
    switch <profile>      set the active profile used when --profile is not given
    print-access-token    print the resolved bearer (for scripting)
  service
    list    --org <organization-id>
    get     <service-id>
    publish --file <definition> --service-id <service-id> [--var KEY=VALUE ...] [--track v1] [--dry-run]
  schema
    lint    --dir <migrations-dir>
    apply   --dir <migrations-dir> [--database-url <postgres-url>] [--allow-destructive]
            [--adopt-dbup-table <schema.table> | --baseline <file-name>]
  version
```

Typical CI flow, after the images for this commit are pushed:

```bash
zentoris service publish -f infra/my-api.json --service-id "$MY_API_SERVICE_ID" --var "commit=$GITHUB_SHA"
```

`service publish` reads one service's definition from a committed file and publishes it as a new
immutable version:

```jsonc
{
  "name": "my-api",
  "definition": { "schemaVersion": 1, "components": [
    // ${commit} is filled by --var at publish time. The image is resolved to a digest first and
    // the digest is stamped beside this reference, so both are readable in the published version.
    { "id": "api", "variants": [{ "type": "container", "image": "ghcr.io/me/my-api:${commit}" }] }
  ] }
}
```

One file describes one service, and one call publishes one service: several services are several
calls, independent of each other, so one failing leaves the rest untouched. The service must already
exist - publishing never creates one - and is named by **id** rather than by name, so the same
committed file publishes to any deployment and the value that differs between deployments lives in
the pipeline's configuration instead of in the repository.

A resolved variant also gets `archs`, the CPU architectures the image runs on (`amd64`, `arm64`),
when the platform reports them. Publish is rejected without `archs`. A variant already pinned in
the file is not resolved: set its `archs` by hand. An `archs` set by hand on an unpinned variant is
kept when the platform reports none.

Everything else in the definition is passed through exactly as written: an image variable is
substituted by the platform at publish time, and a variable reference is resolved when a version is
deployed.

### Infrastructure code as files

An infrastructure component's OpenTofu code can stay in real `.tf` files instead of being pasted
into the definition as strings. Point its inline source at a directory:

```jsonc
{ "id": "federation", "variants": [
  { "type": "managed", "tool": { "type": "opentofu",
    "source": { "type": "inline", "dir": "federation" } } }
] }
```

`dir` is relative to the definition file, never to the working directory, so the same file publishes
from a repository root and from a CI checkout. At publish time the infrastructure code in that
directory - `.tf`, `.tfvars`, `.tf.json` and `.tfvars.json`, the four shapes OpenTofu loads - is read
and sent as the component's contents; `dir` itself never leaves your machine, and
the platform stores exactly what it would have stored had you written the contents out by hand.

The read is deliberately narrow: flat (a subdirectory is not descended into - a module belongs in a
source of its own), regular files only (a symlink is not followed), and other files such as a README
are skipped rather than rejected. `--dry-run` lists what each component would publish, without a
single request.

### Schema migrations as files

A database component's `schema` can likewise name a directory of SQL files instead of carrying them
as a `files` map:

```jsonc
{ "id": "db", "kind": "database",
  "schema": { "type": "versioned", "dir": "../services/my-api/db/migrations" } }
```

At publish time the `.sql` files in that directory are read and sent as `schema.files` (file name ->
contents); `dir` never leaves your machine and every other `schema` field is sent as written. The
read is flat and skips files that do not end in `.sql`. An entry that looks like a migration but
cannot be published as one is refused rather than skipped, so no migration is silently left out: a
name ending in `.SQL` or another letter case, a name starting with a dot (such as `._0001.sql`), a
`.sql` entry that is not a regular file (a symlink or a directory), and a file that is not valid
UTF-8 or contains a NUL byte. Unlike an inline source, this directory may sit above
the definition file, but only inside the git work tree that holds it - the path is checked after
symlinks are resolved. Outside a git work tree it must sit beneath the definition file. The limits
are 2000 files, 2 MiB per file and 8 MiB in total.

The platform compiles a published version's schema, and `service publish` waits for that compile
(at most 10 minutes). It prints the compile report on stderr - refusals, files flagged as
destructive, lock hazards and warnings, each with the fix the platform suggests, such as the line to
add - and adds the outcome (`schema.status`, `schema.report`) to its JSON result. It exits non-zero
when the schema was rejected, when the wait ran out, and when the result could not be read; the
version is already published in each case, so publishing again adds a new version rather than
retrying this one. Read failures that pass (the network, a 5xx, a 429) are retried within the wait,
and an interrupt (Ctrl-C) stops the wait but still prints the result. Reading the compile result
needs the `main:services:read` scope; when the publish already reported the schema as ready, a
report that cannot be read is only a warning and the exit status is 0.

The JSON result is printed on failure too, so the published version's id is never lost - which
means a pipeline must not take a printed result for success. Check the exit status (with
`set -o pipefail` when piping the output, e.g. into `jq`) or check that `.schema.status` is
`"ready"`.

### Checking and applying migrations locally

`schema lint` and `schema apply` work on the same kind of directory, with no login and no API
call - the code is the exported `schema` package (`github.com/zentoris-labs/ztr-cli/schema`):

```bash
zentoris schema lint --dir db/migrations
ZENTORIS_DATABASE_URL='postgres://app:<password>@localhost:5432/app?sslmode=disable' \
  zentoris schema apply --dir db/migrations
```

The example applies to a throwaway database on your own machine, so it turns TLS off with
`sslmode=disable`. Without `sslmode` a connection uses libpq's default, `prefer`: it tries TLS
without checking the server's certificate and silently falls back to an unencrypted connection.
For any database that is not on your machine, add `sslmode=verify-full`, which requires TLS and
checks that the certificate is valid for the host (add `sslrootcert=<CA file>` when the server's
certificate is not signed by a CA your system trusts).

`lint` prints the compile report - refusals, destructive changes, lock hazards and other
warnings per file - and exits non-zero when the set is refused. `apply` applies the pending
files in file-name order, each recorded in the ledger table `zentoris.schema_migrations` inside
the database, so a second run applies nothing; it prints the run's result and exits non-zero
unless the verdict is `applied` or `up-to-date`. A file runs in one transaction unless its first
lines say `-- zentoris:txmode none`. Both commands refuse a `--dir` holding no `*.sql` file.

The database URL (`--database-url` or `ZENTORIS_DATABASE_URL`) is never printed. Fields it
leaves out come from the standard `PG*` environment variables, as with any libpq client:
`--database-url postgres://localhost:5432` with `PGUSER`, `PGPASSWORD` and `PGDATABASE` set
uses those.

A pending file that deletes or may rewrite data is applied only with `--allow-destructive`: a
`DROP TABLE`, `DROP SCHEMA`, `DROP MATERIALIZED VIEW`, `DROP SEQUENCE`, `DROP EXTENSION`,
`DROP OWNED` or any `DROP ... CASCADE` (`ALTER TABLE ... DROP CONSTRAINT ... CASCADE` included),
a `TRUNCATE`, a `DELETE` or `UPDATE` without `WHERE` (also inside a `WITH`, a
`CREATE TABLE ... AS`, an `EXPLAIN` or a `PREPARE`), a `MERGE` that updates or deletes, a dropped
column, a column or composite-attribute type change, and a `DO` block, whose body is not
checked. Without the flag the run ends
`needs-approval`, names the file and exits non-zero. The check reads each statement, not the code
it calls, so some ways to lose data are not flagged: `CALL`, a `SELECT` of a function, an
`UPDATE` or `DELETE` with a `WHERE` that matches every row, `INSERT ... ON CONFLICT DO UPDATE`,
`ALTER SEQUENCE ... RESTART` or `setval`, `CREATE RULE` and `ALTER EXTENSION ... UPDATE`. Review
those yourself. The run is all or nothing: the additive
files before a destructive one are not applied either. An empty database is the exception and
gets every file, destructive ones included, without the flag.

A database that already has a schema but no ledger is refused unless you say which files it
holds: `--adopt-dbup-table public.app_schemaversions` takes over a DbUp journal, and
`--baseline <file-name>` (a file name from `--dir`, not a path) records that file and every
file before it as applied. `apply` needs a direct session to PostgreSQL, not a
transaction-mode pooler. A database holds one ledger, so it takes one migration directory:
two sets applied to the same database (or two declarative schemas on different namespaces) share
the ledger and the run lock and would collide.

A concurrent index statement in a `-- zentoris:txmode none` file (`CREATE INDEX CONCURRENTLY`,
`REINDEX ... CONCURRENTLY`, `DROP INDEX CONCURRENTLY`) blocks no reads or writes, but it waits for
every older transaction in the database - a long report or a backup too. It may wait up to ten
minutes for each, where every other statement gives up a lock wait after three seconds and is
retried; `apply` prints a progress line while it waits, and fails the file when a wait runs out
(a backup that runs longer than ten minutes fails it). One statement may wait several times - for
the table's writers, before it validates the index, and once for each older transaction in turn -
so its total time has no fixed bound; interrupt `apply` to stop it.

## Building from source

```bash
git clone https://github.com/zentoris-labs/ztr-cli.git
cd ztr-cli
go build -o zentoris ./cmd/zentoris
./zentoris --help
```

Run the checks the way CI does:

```bash
gofmt -l .
go vet ./...
go test ./...
```

## Status

`auth` (all four sources), `service` (list / get / publish) and `schema` (lint / apply) are usable. **`service publish` changed shape in
v0.5.0**: it publishes one service per call, taking `--service-id` where it used to take a
multi-service catalog file and `--org`. A pre-v0.5.0 invocation fails on the unknown flag rather
than doing something unexpected. An expired login is
renewed silently from its refresh token before each command, so you sign in once and only
re-authenticate when the refresh token itself expires or is revoked. Issues and pull requests are
welcome.

## License

[Apache-2.0](LICENSE).
