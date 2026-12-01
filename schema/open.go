package schema

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
// PGUSER, ...), as with any libpq client.
//
// Percent-encode reserved characters in the password and in a socket path: an '@' is
// accepted only as the single separator between the user information and the host, so a
// URL with a second '@', or with one in the path, query or fragment, is rejected. That
// shape is what an unencoded '/', '?', '#' or '@' in a password produces, and parsing it
// would move part of the password into a field an error message prints.
//
// No returned error quotes the URL: an empty one yields ErrEmptyURL, and one that is
// rejected as above or does not parse yields ErrInvalidURL. A connection the server
// refused (a failed password, a database that does not exist) is reported by its SQLSTATE
// and condition name only, never the server's text. Any other connection failure (a
// refused dial, a TLS failure) returns the driver's message, which can echo the user,
// database and query-parameter names and values the caller chose but never the password.
// When ctx ended, the error wraps ctx.Err().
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
		return nil, connectError(ctx.Err(), connectText(err))
	}
	return db, nil
}

// connectText is the text of a failed connection: for an error the server sent, only its
// SQLSTATE and condition name, because the server's message can echo names and values
// (and is localized); otherwise the driver's own message.
func connectText(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		text := "the server refused the connection: SQLSTATE " + pgErr.Code
		if name := conditionNames[pgErr.Code]; name != "" {
			text += " (" + name + ")"
		}
		return text
	}
	return err.Error()
}

// connectError builds the error Open returns for a failed connection: the driver's text,
// not a wrapped driver error, so the API stays free of driver types - except that a
// finished context is wrapped so callers can test for cancellation and deadlines. The
// driver text usually ends with the context error already; that tail is not repeated.
func connectError(ctxErr error, text string) error {
	if ctxErr == nil {
		return errors.New("schema: connect to database: " + text)
	}
	text = strings.TrimRight(strings.TrimSuffix(text, ctxErr.Error()), ": ")
	if text == "" {
		return fmt.Errorf("schema: connect to database: %w", ctxErr)
	}
	return fmt.Errorf("schema: connect to database: %s: %w", text, ctxErr)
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
