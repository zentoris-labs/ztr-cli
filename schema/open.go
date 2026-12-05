package schema

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

// ErrEmptyURL is returned by Open when the database URL is empty or only whitespace.
var ErrEmptyURL = errors.New("schema: empty database URL")

// ErrInvalidURL is returned by Open when the database URL, or a PG* environment
// variable it is combined with, cannot be used. The error deliberately carries no detail
// from either, because the URL may hold a password.
var ErrInvalidURL = errors.New("schema: invalid connection URL or PG* setting")

// Open connects to the PostgreSQL database named by url and checks that it answers
// before returning. The caller owns the returned *sql.DB and must Close it.
//
// The URL must use the postgres:// or postgresql:// scheme; libpq key=value connection
// strings are not accepted. Leading and trailing whitespace is ignored. Fields the URL
// leaves out take libpq's defaults, including the PG* environment variables (PGHOST,
// PGUSER, ...), as with any libpq client. Without sslmode (in the URL or PGSSLMODE) the
// connection uses sslmode=prefer: TLS without a certificate check, and a silent fallback
// to an unencrypted connection. Set sslmode=verify-full (with sslrootcert when the
// server's CA is not a system one) for any database not on the local machine.
//
// Percent-encode reserved characters in the password and in a socket path: an '@' is
// accepted only as the single separator between the user information and the host, so a
// URL with a second '@', or with one in the path, query or fragment, is rejected. That
// shape is what an unencoded '/', '?', '#' or '@' in a password produces, and parsing it
// would move part of the password into a field an error message prints.
//
// No returned error quotes the URL: an empty one yields ErrEmptyURL, and one that is
// rejected as above or does not parse yields ErrInvalidURL. A failed connection yields a
// *ConnectError: one the server refused (a failed password, a database that does not
// exist) is reported by its SQLSTATE and condition name only, never the server's text.
// Any other connection failure (a refused dial, a TLS failure) carries the driver's
// message, which can echo the user, database and query-parameter names and values the
// caller chose but never the password. When ctx ended, the error wraps ctx.Err().
func Open(ctx context.Context, url string) (*sql.DB, error) {
	url = strings.TrimSpace(url)
	if url == "" {
		return nil, ErrEmptyURL
	}
	url, ok := normalizeScheme(url)
	if !ok || !singleAt(url) {
		return nil, ErrInvalidURL
	}
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		return nil, ErrInvalidURL
	}
	db := stdlib.OpenDB(*cfg)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, connectError(ctx.Err(), err)
	}
	return db, nil
}

// ConnectError is the error Open returns when it cannot connect. Callers test for it
// with errors.As.
//
// When the server refused the connection (a failed password, a database that does not
// exist), SQLState and Condition name the refusal and Error() is only those two, because
// the server's message can echo names and values (and is localized). Otherwise SQLState
// and Condition are empty and Error() keeps the driver's description of the connection
// attempt, which can name the user, database, host address and query parameters the
// caller chose, but never the password. A caller that must not log the host or user
// logs SQLState and Condition rather than Error().
//
// No field holds the URL, user, host or database name.
type ConnectError struct {
	// SQLState is PostgreSQL's five-character error code of a refusal the server sent,
	// for example "28P01"; empty when the server sent none.
	SQLState string
	// Condition is the SQLSTATE's condition name, for example "invalid_password"; empty
	// when SQLState is empty or not a code PostgreSQL 17 documents.
	Condition string
	// Err carries only the context's error (context.Canceled or
	// context.DeadlineExceeded) when the context ended, else nil; Unwrap returns it. It is
	// never a driver error: a refused dial or a TLS failure is told apart only by the
	// text.
	Err error

	text string
}

// Error renders the failure as one line starting "schema: connect to database: ". For a
// ConnectError built by the caller, without Open's text, it is derived from the fields.
func (e *ConnectError) Error() string {
	if e.text != "" {
		return e.text
	}
	text := "the connection failed"
	if e.SQLState != "" {
		text = refusalText(e.SQLState, e.Condition)
	}
	return connectErrorText(e.Err, text)
}

// Unwrap returns Err.
func (e *ConnectError) Unwrap() error { return e.Err }

// connectError builds the error Open returns for a failed connection err, with ctxErr
// the context's error at that point. The driver text usually ends with the context
// error already; that tail is not repeated.
func connectError(ctxErr, err error) *ConnectError {
	e := &ConnectError{Err: ctxErr}
	text := err.Error()
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		e.SQLState, e.Condition = pgErr.Code, conditionNames[pgErr.Code]
		text = refusalText(e.SQLState, e.Condition)
	}
	e.text = connectErrorText(ctxErr, text)
	return e
}

// refusalText is the text of a connection the server refused: its SQLSTATE and
// condition name only.
func refusalText(sqlState, condition string) string {
	text := "the server refused the connection: SQLSTATE " + sqlState
	if condition != "" {
		text += " (" + condition + ")"
	}
	return text
}

// connectErrorText is the text of a failed connection: text, the failure without the
// "schema: connect to database: " prefix, with the context error appended once.
func connectErrorText(ctxErr error, text string) string {
	const prefix = "schema: connect to database: "
	if ctxErr == nil {
		return prefix + text
	}
	text = strings.TrimRight(strings.TrimSuffix(text, ctxErr.Error()), ": ")
	if text == "" {
		return prefix + ctxErr.Error()
	}
	return prefix + text + ": " + ctxErr.Error()
}

// normalizeScheme reports whether url starts with postgres:// or postgresql://, in any
// letter case, and returns it with the scheme lower-cased (the driver only recognizes
// lower case).
func normalizeScheme(url string) (string, bool) {
	for _, scheme := range []string{"postgres://", "postgresql://"} {
		if len(url) >= len(scheme) && strings.EqualFold(url[:len(scheme)], scheme) {
			return scheme + url[len(scheme):], true
		}
	}
	return "", false
}

// singleAt reports whether a URL (with its scheme already checked) uses '@' only as the
// one separator between user information and host. The authority runs from "://" to the
// first '/', '?' or '#'; it may hold at most one '@', and nothing after it may hold any.
func singleAt(url string) bool {
	rest := url[strings.Index(url, "://")+len("://"):]
	end := strings.IndexAny(rest, "/?#")
	if end < 0 {
		end = len(rest)
	}
	return strings.Count(rest[:end], "@") <= 1 && !strings.Contains(rest[end:], "@")
}
