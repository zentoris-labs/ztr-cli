// Package schema connects to PostgreSQL and is where this module's support for applying
// versioned SQL migrations will live.
//
// Today it provides only Open, which opens and checks a database connection; the
// migration engine is added in later releases.
//
// It is the one exported package of this module, so that other Go programs can use
// exactly the semantics `zentoris` uses. Its API is not yet stable: before the module
// reaches v1.0.0 an exported identifier may change or be removed in any minor release,
// and every such change is called out in the release notes. See
// docs/decisions/0005-exported-schema-package.md for the full promise.
//
// Database access goes through database/sql with the pgx driver
// (github.com/jackc/pgx/v5/stdlib), so callers hold a plain *sql.DB.
package schema
