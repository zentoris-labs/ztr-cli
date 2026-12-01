package schema

import (
	"context"
	"errors"
	"fmt"
	"net"
	neturl "net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// testDatabaseEnv names the PostgreSQL URL the integration tests run against. It is a
// test-only variable, not a setting of the CLI; when it is unset the tests that need a
// database skip - except in CI, where an unset variable is a broken setup, not a reason
// to skip.
const testDatabaseEnv = "ZENTORIS_TEST_DATABASE_URL"

// testDatabaseURL returns the integration-test database URL. Without one it skips the
// test locally and fails it in CI (CI=true), so CI cannot pass by silently skipping.
func testDatabaseURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv(testDatabaseEnv)
	if url != "" {
		return url
	}
	if os.Getenv("CI") == "true" {
		t.Fatalf("%s is not set but CI=true; the CI job must provide a PostgreSQL", testDatabaseEnv)
	}
	t.Skipf("%s is not set; skipping a test that needs a real PostgreSQL", testDatabaseEnv)
	return ""
}

// clearPGEnv unsets the libpq environment for one test, so ambient PG* settings on
// the machine running the tests cannot change what Open parses or dials.
func clearPGEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"PGHOST", "PGPORT", "PGDATABASE", "PGUSER", "PGPASSWORD", "PGSERVICE",
		"PGSERVICEFILE", "PGSSLMODE", "PGSSLCERT", "PGSSLKEY", "PGSSLROOTCERT",
		"PGSSLPASSWORD", "PGSSLSNI", "PGSSLNEGOTIATION", "PGAPPNAME", "PGCONNECT_TIMEOUT",
		"PGTARGETSESSIONATTRS", "PGTZ", "PGOPTIONS", "PGCHANNELBINDING", "PGREQUIREAUTH",
		"PGSSLCERTMODE", "PGMINPROTOCOLVERSION", "PGMAXPROTOCOLVERSION",
	} {
		// t.Setenv restores the original value after the test; Unsetenv then removes the
		// variable, because the driver rejects some of them (PGSSLCERTMODE) when set empty.
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatalf("unset %s: %v", name, err)
		}
	}
	// An unset PGPASSFILE falls back to ~/.pgpass; point it at a file that does not exist.
	t.Setenv("PGPASSFILE", filepath.Join(t.TempDir(), "no-pgpass"))
}

// closedPort returns a loopback port nothing listens on: it binds an ephemeral port and
// releases it, so dialing it is refused without touching any real service.
func closedPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	return strconv.Itoa(port)
}

// errConnect marks a table case that must fail on connecting, not on validation.
var errConnect = errors.New("a connection failure")

// checkOpenErr opens url and checks the error against want: a sentinel, or errConnect for
// any error that is neither sentinel.
func checkOpenErr(t *testing.T, url string, want error) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	db, err := Open(ctx, url)
	if err == nil {
		_ = db.Close()
		t.Fatal("Open succeeded, want an error")
	}
	isSentinel := errors.Is(err, ErrInvalidURL) || errors.Is(err, ErrEmptyURL)
	switch {
	case want == errConnect && isSentinel:
		t.Fatalf("error = %v, want a connection failure", err)
	case want != errConnect && !errors.Is(err, want):
		t.Fatalf("error = %v, want %v", err, want)
	}
	return err
}

func TestOpenRejectsEmptyURL(t *testing.T) {
	for _, url := range []string{"", " ", "\t\n"} {
		db, err := Open(context.Background(), url)
		if !errors.Is(err, ErrEmptyURL) {
			if db != nil {
				_ = db.Close()
			}
			t.Errorf("Open(%q) error = %v, want ErrEmptyURL", url, err)
		}
	}
}

func TestOpenURLShape(t *testing.T) {
	clearPGEnv(t)
	port := closedPort(t)
	tests := []struct {
		name string
		url  string
		want error
	}{
		{"leading space on a valid URL", " postgres://u@127.0.0.1:" + port + "/db", errConnect},
		{"trailing newline on a valid URL", "postgres://u@127.0.0.1:" + port + "/db\n", errConnect},
		{"postgresql scheme", "postgresql://u@127.0.0.1:" + port + "/db", errConnect},
		{"upper-case scheme", "POSTGRES://u@127.0.0.1:" + port + "/db", errConnect},
		{"socket directory with %40 for @", "postgres:///db?host=" + neturl.QueryEscape(t.TempDir()+"/postgresql@17"), errConnect},
		{"socket directory with a literal @", "postgres:///db?host=" + neturl.QueryEscape(t.TempDir()) + "/postgresql@17", ErrInvalidURL},
		{"%40 in the database name", "postgres://u:pass@127.0.0.1:" + port + "/my%40db", errConnect},
		{"%40 in the password", "postgres://u:a%40b@127.0.0.1:" + port + "/db", errConnect},
		{"key=value string", "host=127.0.0.1 port=" + port + " user=u", ErrInvalidURL},
		{"other scheme", "mysql://u@127.0.0.1:" + port + "/db", ErrInvalidURL},
		{"scheme prefix only", "postgresx://u@127.0.0.1:" + port + "/db", ErrInvalidURL},
		{"no scheme", "u@127.0.0.1:" + port + "/db", ErrInvalidURL},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { checkOpenErr(t, tt.url, tt.want) })
	}
}

func TestOpenRejectsBadPGSetting(t *testing.T) {
	clearPGEnv(t)
	t.Setenv("PGSSLMODE", "bogus")
	checkOpenErr(t, "postgres://u@127.0.0.1:"+closedPort(t)+"/db", ErrInvalidURL)
}

func TestOpenErrorHidesPassword(t *testing.T) {
	// A connection string may carry a password; no error may repeat any of it. The probe
	// sits inside each password, so a partial leak (a tail after a split) still shows.
	const probe = "PROBEPW"
	clearPGEnv(t)
	port := closedPort(t)
	addr := "127.0.0.1:" + port
	tests := []struct {
		name string
		url  string
		want error
	}{
		{"malformed URL", "postgres://user:" + probe + "@[::1/db", ErrInvalidURL},
		{"key=value, spaced password, bad sslmode", "host=127.0.0.1 port=" + port +
			" user=u password = " + probe + " sslmode=bogus", ErrInvalidURL},
		{"key=value, valid", "host=127.0.0.1 port=" + port + " user=u password=" + probe, ErrInvalidURL},
		{"unencoded @ in password", "postgres://user:abc@" + probe + "@" + addr + "/db", ErrInvalidURL},
		{"password starting with /", "postgres://user:/" + probe + "@" + addr + "/db", ErrInvalidURL},
		{"/ inside password", "postgres://user:123/" + probe + "@" + addr + "/db", ErrInvalidURL},
		{"? inside password", "postgres://user:123?" + probe + "@" + addr + "/db", ErrInvalidURL},
		{"# inside password", "postgres://user:123#" + probe + "@" + addr + "/db", ErrInvalidURL},
		{"@ then ? in password", "postgres://user:x@" + probe + "?a=b@" + addr + "/db", ErrInvalidURL},
		{"/ then ? in password", "postgres://user:/" + probe + "?a=b@" + addr + "/db", ErrInvalidURL},
		{"unreachable host", "postgres://user:" + probe + "@" + addr + "/db?connect_timeout=2", errConnect},
		{"unreachable host, encoded @ in password", "postgres://user:a%40" + probe + "@" + addr + "/db?connect_timeout=2", errConnect},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkOpenErr(t, tt.url, tt.want)
			if strings.Contains(err.Error(), probe) {
				t.Fatalf("error leaks the password: %v", err)
			}
		})
	}
}

func TestOpenConnectErrorIsPlainText(t *testing.T) {
	clearPGEnv(t)
	err := checkOpenErr(t, "postgres://u@127.0.0.1:"+closedPort(t)+"/db?connect_timeout=2", errConnect)
	if errors.Unwrap(err) != nil {
		t.Fatalf("connect error wraps %T; the API must not expose driver types", errors.Unwrap(err))
	}
	var ce *ConnectError
	if !errors.As(err, &ce) {
		t.Fatalf("error = %T %v, want a *ConnectError", err, err)
	}
	if ce.SQLState != "" || ce.Condition != "" {
		t.Fatalf("SQLState, Condition = %q, %q for a refused dial, want both empty", ce.SQLState, ce.Condition)
	}
}

func TestOpenCancelledContext(t *testing.T) {
	clearPGEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	db, err := Open(ctx, "postgres://u@127.0.0.1:"+closedPort(t)+"/db")
	if err == nil {
		_ = db.Close()
		t.Fatal("Open succeeded with a cancelled context, want an error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want one wrapping context.Canceled", err)
	}
}

func TestConnectError(t *testing.T) {
	const text = "failed to connect to `user=app database=db`: server refused"
	tests := []struct {
		name   string
		ctxErr error
		text   string
		want   string
	}{
		{"plain", nil, text, "schema: connect to database: " + text},
		{"cancelled, driver text ends with it", context.Canceled, text + ": context canceled",
			"schema: connect to database: " + text + ": context canceled"},
		{"cancelled, driver text without it", context.Canceled, text,
			"schema: connect to database: " + text + ": context canceled"},
		{"cancelled, driver text is only it", context.Canceled, "context canceled",
			"schema: connect to database: context canceled"},
		{"deadline", context.DeadlineExceeded, text + ": context deadline exceeded",
			"schema: connect to database: " + text + ": context deadline exceeded"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := connectError(tt.ctxErr, errors.New(tt.text))
			if err.Error() != tt.want {
				t.Fatalf("error = %q\nwant      %q", err, tt.want)
			}
			if err.SQLState != "" || err.Condition != "" {
				t.Fatalf("SQLState, Condition = %q, %q for a driver error, want both empty", err.SQLState, err.Condition)
			}
			if tt.ctxErr == nil && errors.Unwrap(err) != nil {
				t.Fatalf("error wraps %v, want plain text", errors.Unwrap(err))
			}
			if tt.ctxErr != nil && !errors.Is(err, tt.ctxErr) {
				t.Fatalf("error does not wrap %v", tt.ctxErr)
			}
		})
	}
}

// TestOpenServerRefusalCarriesNoServerText: a connection the server refuses is reported
// by SQLSTATE and condition name; the server's text, which names the user or database,
// never reaches the error.
func TestOpenServerRefusalCarriesNoServerText(t *testing.T) {
	base := testDatabaseURL(t)
	u, err := neturl.Parse(base)
	if err != nil {
		t.Fatalf("parse test URL: %v", err)
	}
	wrongPassword := *u
	wrongPassword.User = neturl.UserPassword(u.User.Username(), "wrong-password-not-real")
	missingDB := *u
	missingDB.Path = "/ztr_no_such_database_9f2c"
	tests := []struct {
		name      string
		url       string
		want      string
		sqlState  string
		condition string
		// texts the server's message would carry
		never []string
	}{
		{"wrong password", wrongPassword.String(), "SQLSTATE 28P01 (invalid_password)", "28P01", "invalid_password",
			[]string{"password authentication", "wrong-password-not-real", "FATAL"}},
		{"missing database", missingDB.String(), "SQLSTATE 3D000 (invalid_catalog_name)", "3D000", "invalid_catalog_name",
			[]string{"does not exist", "ztr_no_such_database_9f2c", "FATAL"}},
	}
	// Neither the user, the host nor the database name may reach the text.
	identity := []string{u.Hostname(), strings.TrimPrefix(u.Path, "/")}
	if name := u.User.Username(); name != "" {
		identity = append(identity, name)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			db, err := Open(ctx, tt.url)
			if err == nil {
				_ = db.Close()
				t.Fatalf("Open succeeded, want %s (the test server must check passwords)", tt.want)
			}
			if got, want := err.Error(), "schema: connect to database: the server refused the connection: "+tt.want; got != want {
				t.Fatalf("error = %q\nwant      %q", got, want)
			}
			var ce *ConnectError
			if !errors.As(err, &ce) {
				t.Fatalf("error = %T %v, want a *ConnectError", err, err)
			}
			if ce.SQLState != tt.sqlState || ce.Condition != tt.condition || ce.Err != nil {
				t.Fatalf("ConnectError = %+v, want SQLState %s, Condition %s, no Err", ce, tt.sqlState, tt.condition)
			}
			var pgErr *pgconn.PgError
			var pgConnErr *pgconn.ConnectError
			if errors.As(err, &pgErr) || errors.As(err, &pgConnErr) {
				t.Fatalf("error exposes a driver error: %+v", err)
			}
			for _, s := range append(append([]string{}, tt.never...), identity...) {
				if s == "" {
					continue
				}
				if strings.Contains(err.Error(), s) {
					t.Fatalf("error = %v, carries %q", err, s)
				}
			}
		})
	}
}

func TestConnectText(t *testing.T) {
	connectText := func(err error) string {
		return strings.TrimPrefix(connectError(nil, err).Error(), "schema: connect to database: ")
	}
	server := fmt.Errorf("failed to connect: %w", &pgconn.PgError{Severity: "FATAL", Code: "28P01", Message: `password authentication failed for user "app"`})
	if got, want := connectText(server), "the server refused the connection: SQLSTATE 28P01 (invalid_password)"; got != want {
		t.Errorf("server error text = %q, want %q", got, want)
	}
	unknown := &pgconn.PgError{Code: "ZZ999", Message: "x"}
	if got, want := connectText(unknown), "the server refused the connection: SQLSTATE ZZ999"; got != want {
		t.Errorf("unknown code text = %q, want %q", got, want)
	}
	dial := errors.New("dial tcp 127.0.0.1:1: connect: connection refused")
	if got := connectText(dial); got != dial.Error() {
		t.Errorf("dial error text = %q, want the driver's own", got)
	}
}

func TestOpenSelectOne(t *testing.T) {
	url := testDatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	db, err := Open(ctx, url)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	var got int
	if err := db.QueryRowContext(ctx, "SELECT 1").Scan(&got); err != nil {
		t.Fatalf("SELECT 1: %v", err)
	}
	if got != 1 {
		t.Fatalf("SELECT 1 = %d, want 1", got)
	}
}

// A ConnectError the caller builds has a text derived from its fields, never "".
func TestConnectErrorFromFields(t *testing.T) {
	tests := []struct {
		err  *ConnectError
		want string
	}{
		{&ConnectError{SQLState: "28P01"}, "schema: connect to database: the server refused the connection: SQLSTATE 28P01"},
		{&ConnectError{SQLState: "28P01", Condition: "invalid_password"}, "schema: connect to database: the server refused the connection: SQLSTATE 28P01 (invalid_password)"},
		{&ConnectError{Err: context.Canceled}, "schema: connect to database: the connection failed: context canceled"},
		{&ConnectError{}, "schema: connect to database: the connection failed"},
	}
	for _, tt := range tests {
		if got := tt.err.Error(); got != tt.want {
			t.Errorf("%+v: Error() = %q, want %q", *tt.err, got, tt.want)
		}
	}
}
