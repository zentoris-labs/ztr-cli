package commands

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	neturl "net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/zentoris-labs/ztr-cli/schema"
)

// fakeSecret is the password of every URL these tests build; it must never be printed.
const fakeSecret = "test-secret-not-real"

// migrationDir writes a migration directory holding files (name -> content).
func migrationDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestSchemaLint(t *testing.T) {
	cases := []struct {
		name         string
		files        map[string]string
		wantErr      error
		wantAccepted bool
		wantRule     string // a refusal rule the report must carry
	}{
		{
			name: "accepted set",
			files: map[string]string{
				"0001_users.sql": "CREATE TABLE users (id bigint PRIMARY KEY);\n",
				"0002_index.sql": "-- zentoris:txmode none\nCREATE INDEX CONCURRENTLY IF NOT EXISTS users_id ON users (id);\n",
				"notes.txt":      "not a migration",
			},
			wantAccepted: true,
		},
		{
			name: "concurrent index in a transactional file is refused",
			files: map[string]string{
				"0001_users.sql": "CREATE TABLE users (id bigint PRIMARY KEY);\n",
				"0002_index.sql": "CREATE INDEX CONCURRENTLY users_id ON users (id);\n",
			},
			wantErr:  errLintRefused,
			wantRule: "non-transactional-statement",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, _, err := runSplit(t, newSchemaCmd(), "lint", "--dir", migrationDir(t, tc.files))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			// The report is printed whether or not the set is refused, as one JSON document.
			var report schema.Report
			if jerr := json.Unmarshal([]byte(stdout), &report); jerr != nil {
				t.Fatalf("stdout is not one JSON report: %v\n%s", jerr, stdout)
			}
			if report.Accepted != tc.wantAccepted {
				t.Errorf("accepted = %v, want %v", report.Accepted, tc.wantAccepted)
			}
			if tc.wantRule != "" && !strings.Contains(stdout, `"rule": "`+tc.wantRule+`"`) {
				t.Errorf("report lacks rule %q:\n%s", tc.wantRule, stdout)
			}
		})
	}
}

func TestSchemaLintBadDir(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"no dir", []string{"lint"}, "--dir is required"},
		{"missing dir", []string{"lint", "--dir", filepath.Join(t.TempDir(), "nope")}, "--dir: not found"},
		{"invalid name", []string{"lint", "--dir", migrationDir(t, map[string]string{"0001.SQL": "SELECT 1;"})}, "0001.SQL"},
		{"empty directory", []string{"lint", "--dir", migrationDir(t, map[string]string{})}, "holds no *.sql migration files"},
		{"no sql files", []string{"lint", "--dir", migrationDir(t, map[string]string{"README.md": "x"})}, "holds no *.sql migration files"},
		{"an argument", []string{"lint", "--dir", migrationDir(t, map[string]string{"0001_a.sql": "SELECT 1;"}), "extra"}, "takes no arguments"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, _, err := runSplit(t, newSchemaCmd(), tc.args...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want nothing", stdout)
			}
		})
	}
}

// runRootSplit runs a fresh command tree with args and returns stdout and stderr apart.
func runRootSplit(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	root := NewRootCmd()
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(args)
	err = root.Execute()
	return out.String(), errOut.String(), err
}

// TestBareSchemaShowsHelpOnly: bare zentoris schema shows help and exits 0 without
// resolving the domain or the profile, so neither a bad ZENTORIS_DOMAIN nor an
// unreadable state file gets in the way or adds a warning.
func TestBareSchemaShowsHelpOnly(t *testing.T) {
	isolate(t)
	t.Setenv("ZENTORIS_DOMAIN", "https://not-a-domain.example.test")
	dir := filepath.Join(os.Getenv("HOME"), ".zentoris")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte("{ not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := runRootSplit(t, "schema")
	if err != nil || stderr != "" || !strings.Contains(stdout, "Usage:") {
		t.Errorf("zentoris schema: err %v, stderr %q, stdout %q; want help, exit 0, nothing on stderr", err, stderr, stdout)
	}
}

// TestSchemaFlagErrorsNameDefinedFlagsOnly: a flag the schema commands define is named
// (a missing or bad value), never its value; an unknown long flag is named only when its
// name has the shape of a flag name, and never with its value; an unknown shorthand is
// not named, since its group may be the leaked text.
func TestSchemaFlagErrorsNameDefinedFlagsOnly(t *testing.T) {
	isolate(t)
	const secret = "Pw.probe/not_real+90bd"
	tests := []struct {
		args []string
		want string
	}{
		{[]string{"schema", "lint", "--dir"}, "zentoris schema lint: flag --dir needs a value; see --help"},
		{[]string{"--insecure=" + secret, "schema", "lint"}, "zentoris schema lint: invalid value for flag --insecure; see --help"},
		{[]string{"schema", "apply", "--allow-destructive=" + secret}, "zentoris schema apply: invalid value for flag --allow-destructive; see --help"},
		{[]string{"schema", "lint", "--dri", secret}, "zentoris schema lint: unknown flag --dri; see --help"},
		{[]string{"schema", "lint", "--dri=" + secret}, "zentoris schema lint: unknown flag --dri; see --help"},
		{[]string{"schema", "lint", "--" + secret}, "zentoris schema lint: invalid flag; see --help"},
		{[]string{"schema", "lint", "--" + strings.Repeat("a", 41)}, "zentoris schema lint: invalid flag; see --help"},
		{[]string{"schema", "apply", "-x" + secret}, "zentoris schema apply: invalid flag; see --help"},
	}
	for _, tt := range tests {
		_, stderr, err := runRootSplit(t, tt.args...)
		if err == nil || err.Error() != tt.want {
			t.Errorf("%v: err = %v, want %q", tt.args, err, tt.want)
		}
		if strings.Contains(stderr, secret) {
			t.Errorf("%v: stderr echoes the value: %s", tt.args, stderr)
		}
	}
}

// TestSchemaStrayArgumentsAndBadFlagsAreNeverEchoed: a secret typed in the wrong place
// under the schema commands - as a stray argument, as a bad flag or flag value - is never
// printed back.
func TestSchemaStrayArgumentsAndBadFlagsAreNeverEchoed(t *testing.T) {
	isolate(t)
	t.Setenv(databaseURLEnv, "")
	const secret = "pw-probe-not-real-3b9c"
	url := "postgres://app:" + secret + "@db.example.test:5432/app"
	for _, path := range [][]string{{"schema"}, {"schema", "lint"}, {"schema", "apply"}} {
		for _, bad := range [][]string{
			{url},
			{"--nope=" + url},
			{"-x" + url},
			{"--insecure=" + url},
			{"--var=" + url},
			{"--var", url},
			{"--", url},
		} {
			args := append(append([]string{}, path...), bad...)
			stdout, stderr, _ := runRootSplit(t, args...)
			if strings.Contains(stdout+stderr, secret) {
				t.Errorf("zentoris %v echoes the secret:\n%s%s", args, stdout, stderr)
			}
		}
	}
}

// TestPathValuesAreNeverPrinted: a --dir that cannot be read is reported by the
// flag and the kind of failure, never by its value, which may be a database URL with its
// password swapped in from another flag - with a scheme or without. A value that only
// looks like a URL is still read as a path.
func TestPathValuesAreNeverPrinted(t *testing.T) {
	isolate(t)
	t.Setenv(databaseURLEnv, "")
	const secret = "pw-probe-not-real-51aa"
	url := "postgres://app:" + secret + "@db.example.test/app"
	bare := "app:" + secret + "@db.example.test/app"
	t.Chdir(t.TempDir())
	// A relative path that names a directory with the URL's text and no *.sql files.
	existing := "postgresql://app:" + secret + "@here.example.test/app"
	if err := os.MkdirAll(existing, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("plain-"+secret, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		args []string
		want string
	}{
		{[]string{"schema", "lint", "--dir", url}, "--dir: not found"},
		{[]string{"schema", "lint", "--dir=" + bare}, "--dir: not found"},
		{[]string{"schema", "lint", "--dir", existing}, "--dir holds no *.sql migration files"},
		{[]string{"schema", "lint", "--dir", "plain-" + secret}, "--dir: not a directory"},
		{[]string{"schema", "apply", "--dir", url, "--database-url", "postgres://localhost/x"}, "--dir: not found"},
	}
	if os.Geteuid() != 0 {
		locked := "locked-" + secret
		if err := os.Mkdir(locked, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		tests = append(tests, struct {
			args []string
			want string
		}{[]string{"schema", "lint", "--dir", locked}, "--dir: permission denied"})
	}
	for _, tt := range tests {
		stdout, stderr, err := runRootSplit(t, tt.args...)
		if err == nil || err.Error() != tt.want {
			t.Errorf("%v: err = %v, want %q", tt.args[:2], err, tt.want)
			continue
		}
		if strings.Contains(stdout+stderr+err.Error(), secret) {
			t.Errorf("%v prints the value:\n%s%s", tt.args[:2], stdout, stderr)
		}
	}

	// C://migrations is a path (C:/migrations), not a refused URL.
	if err := os.MkdirAll(filepath.Join("C:", "migrations"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("C:", "migrations", "0001_a.sql"), []byte("SELECT 1;\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runRootSplit(t, "schema", "lint", "--dir", "C://migrations"); err != nil {
		t.Fatalf("lint --dir C://migrations: %v, want it read as a path", err)
	}
}

// A file inside --dir that cannot be read is named by its base name only.
func TestPathErrorNamesAFileInsideByBaseName(t *testing.T) {
	err := pathError("--dir", "/a/b", &fs.PathError{Op: "open", Path: "/a/b/0001_x.sql", Err: fs.ErrPermission})
	if err.Error() != "--dir: 0001_x.sql: permission denied" {
		t.Fatalf("err = %v", err)
	}
	other := errors.New("schema: read migrations: \"0001.SQL\": bad name")
	if pathError("--dir", "/a/b", other) != other {
		t.Fatal("an error that is not about a path changed")
	}
}

func TestSchemaApplyFlagErrors(t *testing.T) {
	t.Setenv(databaseURLEnv, "")
	dir := migrationDir(t, map[string]string{"0001_a.sql": "SELECT 1;\n"})
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"no database", []string{"apply", "--dir", dir}, "--database-url (or ZENTORIS_DATABASE_URL) is required"},
		{"blank database", []string{"apply", "--dir", dir, "--database-url", "  "}, "--database-url (or ZENTORIS_DATABASE_URL) is required"},
		{"dir without sql files", []string{"apply", "--dir", migrationDir(t, map[string]string{}), "--database-url", "postgres://localhost/x"},
			"holds no *.sql migration files"},
		{"baseline is a path", []string{"apply", "--dir", dir, "--database-url", "postgres://localhost/x", "--baseline", "db/0001_a.sql"},
			"--baseline takes the name of a file in --dir, not a path"},
		{"baseline is a windows path", []string{"apply", "--dir", dir, "--database-url", "postgres://localhost/x", "--baseline", `db\0001_a.sql`},
			"--baseline takes the name of a file in --dir, not a path"},
		{"no dir", []string{"apply", "--database-url", "postgres://localhost/x"}, "--dir is required"},
		{"adopt and baseline", []string{"apply", "--dir", dir, "--database-url", "postgres://localhost/x",
			"--adopt-dbup-table", "public.app_schemaversions", "--baseline", "0001_a.sql"}, "adopt-dbup-table baseline"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := run1(t, newSchemaCmd(), tc.args...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

// TestSchemaApplyNeverPrintsDatabaseURL: the URL carries a password, so neither the help
// text (where a flag default would show it), nor an invalid URL, nor a failed connection,
// nor a mistyped flag or a stray argument may print it. None of these reach a database.
func TestSchemaApplyNeverPrintsDatabaseURL(t *testing.T) {
	dir := migrationDir(t, map[string]string{"0001_a.sql": "SELECT 1;\n"})
	closed := "postgres://app:" + fakeSecret + "@127.0.0.1:" + closedLoopbackPort(t) + "/app?sslmode=disable&connect_timeout=5"
	invalid := "postgres://app:" + fakeSecret + "@x@127.0.0.1/app"
	cases := []struct {
		name    string
		env     string
		args    []string
		wantErr bool
		want    string // a text the error must contain
	}{
		{"help with the env set", closed, []string{"apply", "--help"}, false, ""},
		{"connection refused, from the env", closed, []string{"apply", "--dir", dir}, true, ""},
		{"connection refused, from the flag", "", []string{"apply", "--dir", dir, "--database-url", closed}, true, ""},
		{"invalid URL", "", []string{"apply", "--dir", dir, "--database-url", invalid}, true, "invalid connection URL"},
		{"blank flag falls back to the env", closed, []string{"apply", "--dir", dir, "--database-url", ""}, true, "connect to database"},
		{"URL as an argument", "", []string{"apply", "--dir", dir, closed}, true, "takes no arguments"},
		{"space after --database-url=", "", []string{"apply", "--dir", dir, "--database-url=", closed}, true, "takes no arguments"},
		{"single dash", "", []string{"apply", "--dir", dir, "-database-url=" + closed}, true, "invalid flag"},
		{"lint, URL as an argument", "", []string{"lint", "--dir", dir, closed}, true, "takes no arguments"},
		{"lint, single dash", "", []string{"lint", "-dir=" + closed}, true, "invalid flag"},
		{"noun, single dash", "", []string{"-database-url=" + closed}, true, "invalid flag"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(databaseURLEnv, tc.env)
			cmd := newSchemaCmd()
			stdout, stderr, err := runSplit(t, cmd, tc.args...)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			// Cobra prints a returned error itself; check its text as well as both streams.
			all := stdout + stderr
			if err != nil {
				all += err.Error()
			}
			if strings.Contains(all, fakeSecret) {
				t.Fatalf("the database password was printed:\n%s", all)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
			if !tc.wantErr && !strings.Contains(stdout, "--database-url") {
				t.Fatalf("help does not describe --database-url:\n%s", stdout)
			}
		})
	}
}

// closedLoopbackPort returns a loopback port nothing listens on.
func closedLoopbackPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	if err := ln.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	return port
}

// testDatabaseEnv names the PostgreSQL URL the integration tests run against: test-only,
// not a setting of the CLI.
const testDatabaseEnv = "ZENTORIS_TEST_DATABASE_URL"

// testDatabase creates a throwaway database on the server named by
// ZENTORIS_TEST_DATABASE_URL and returns its URL and a handle for inspecting it. Without
// that variable it skips the test, except under CI=true, where it fails it.
func testDatabase(t *testing.T) (string, *sql.DB) {
	t.Helper()
	base := os.Getenv(testDatabaseEnv)
	if base == "" {
		if os.Getenv("CI") == "true" {
			t.Fatalf("%s is not set but CI=true; the CI job must provide a PostgreSQL", testDatabaseEnv)
		}
		t.Skipf("%s is not set; skipping a test that needs a real PostgreSQL", testDatabaseEnv)
	}
	ctx := context.Background()
	admin, err := schema.Open(ctx, base)
	if err != nil {
		t.Fatalf("open the test server: %v", err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "ztr_cmd_" + hex.EncodeToString(b)
	var db *sql.DB
	t.Cleanup(func() {
		if db != nil {
			_ = db.Close()
		}
		_, _ = admin.ExecContext(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		_ = admin.Close()
	})
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	u, err := neturl.Parse(base)
	if err != nil {
		t.Fatalf("parse the test URL: %v", err)
	}
	u.Path = "/" + name
	if db, err = schema.Open(ctx, u.String()); err != nil {
		t.Fatalf("open the test database: %v", err)
	}
	return u.String(), db
}

// applyResult runs `schema apply` and decodes the result it printed.
func applyResult(t *testing.T, args ...string) (schema.Result, string, error) {
	t.Helper()
	stdout, stderr, err := runSplit(t, newSchemaCmd(), append([]string{"apply"}, args...)...)
	var res schema.Result
	if jerr := json.Unmarshal([]byte(stdout), &res); jerr != nil {
		t.Fatalf("stdout is not one JSON result: %v\n%s\nstderr:\n%s", jerr, stdout, stderr)
	}
	// A connected run must not print the URL's password either. The password is matched
	// as a whole token, so a short one ("postgres") cannot match inside unrelated text.
	all := stdout + stderr
	if err != nil {
		all += err.Error()
	}
	for _, u := range append([]string{os.Getenv(databaseURLEnv)}, args...) {
		if p, err := neturl.Parse(u); err == nil && p.User != nil {
			if pw, ok := p.User.Password(); ok && pw != "" {
				token := regexp.MustCompile(`(^|[^A-Za-z0-9_-])` + regexp.QuoteMeta(pw) + `($|[^A-Za-z0-9_-])`)
				if token.MatchString(all) {
					t.Fatalf("the database password was printed:\n%s", all)
				}
			}
		}
	}
	return res, stderr, err
}

func stepNames(res schema.Result) []string {
	names := []string{}
	for _, s := range res.Steps {
		names = append(names, s.Name)
	}
	return names
}

func ledger(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT name || ':' || status FROM zentoris.schema_migrations ORDER BY name`)
	if err != nil {
		t.Fatalf("read the ledger: %v", err)
	}
	defer func() { _ = rows.Close() }()
	out := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

var applyFixture = map[string]string{
	"0001_users.sql": "CREATE TABLE users (id bigint PRIMARY KEY, email text NOT NULL);\n",
	"0002_index.sql": "-- zentoris:txmode none\nCREATE INDEX CONCURRENTLY IF NOT EXISTS users_email ON users (email);\n",
	"0003_seed.sql":  "INSERT INTO users (id, email) VALUES (1, 'a@example.com');\n",
}

// TestSchemaApplyTwice: the first run migrates an empty database, the second applies
// nothing. The URL comes from the environment, as in a shell or CI job.
func TestSchemaApplyTwice(t *testing.T) {
	url, db := testDatabase(t)
	dir := migrationDir(t, applyFixture)
	t.Setenv(databaseURLEnv, url)

	res, stderr, err := applyResult(t, "--dir", dir)
	if err != nil {
		t.Fatalf("first run: %v\n%s", err, stderr)
	}
	if res.Verdict != schema.VerdictApplied || !res.EmptyDatabase {
		t.Fatalf("first run: verdict %q emptyDatabase %v, want applied on an empty database", res.Verdict, res.EmptyDatabase)
	}
	if got, want := strings.Join(stepNames(res), ","), "0001_users.sql,0002_index.sql,0003_seed.sql"; got != want {
		t.Fatalf("first run steps = %s, want %s", got, want)
	}
	if !strings.Contains(stderr, "0001_users.sql") {
		t.Errorf("stderr carries no progress line:\n%s", stderr)
	}

	res, _, err = applyResult(t, "--dir", dir)
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if res.Verdict != schema.VerdictUpToDate || len(res.Steps) != 0 {
		t.Fatalf("second run: verdict %q with %d steps, want up-to-date with none", res.Verdict, len(res.Steps))
	}
	if got, want := strings.Join(ledger(t, db), ","), "0001_users.sql:applied,0002_index.sql:applied,0003_seed.sql:applied"; got != want {
		t.Errorf("ledger = %s, want %s", got, want)
	}
}

// TestSchemaApplyFlagBeatsEnv: --database-url wins over ZENTORIS_DATABASE_URL.
func TestSchemaApplyFlagBeatsEnv(t *testing.T) {
	url, _ := testDatabase(t)
	t.Setenv(databaseURLEnv, "postgres://app:"+fakeSecret+"@127.0.0.1:"+closedLoopbackPort(t)+"/app")
	res, _, err := applyResult(t, "--dir", migrationDir(t, applyFixture), "--database-url", url)
	if err != nil || res.Verdict != schema.VerdictApplied {
		t.Fatalf("verdict %q, err %v; want applied through the flag's URL", res.Verdict, err)
	}
}

// TestSchemaApplyAdoptDbUp: --adopt-dbup-table takes over a database another tool
// migrated and applies only the files its journal lacks; on a database with no schema
// and no journal yet it replays every file.
func TestSchemaApplyAdoptDbUp(t *testing.T) {
	const journal = "public.app_schemaversions"
	dir := migrationDir(t, applyFixture)

	t.Run("journal present", func(t *testing.T) {
		url, db := testDatabase(t)
		for _, q := range []string{
			applyFixture["0001_users.sql"],
			`CREATE TABLE ` + journal + ` (schemaversionsid serial NOT NULL, scriptname character varying(255) NOT NULL, applied timestamp without time zone NOT NULL, CONSTRAINT "PK_app_schemaversions_Id" PRIMARY KEY (schemaversionsid))`,
			`INSERT INTO ` + journal + ` (scriptname, applied) VALUES ('0001_users.sql', now())`,
		} {
			if _, err := db.Exec(q); err != nil {
				t.Fatalf("setup: %v", err)
			}
		}
		res, stderr, err := applyResult(t, "--dir", dir, "--database-url", url, "--adopt-dbup-table", journal)
		if err != nil {
			t.Fatalf("apply: %v\n%s", err, stderr)
		}
		if res.Adopted == nil || res.Adopted.Files != 1 {
			t.Fatalf("adopted = %+v, want one file from the journal", res.Adopted)
		}
		if got, want := strings.Join(stepNames(res), ","), "0002_index.sql,0003_seed.sql"; got != want {
			t.Fatalf("steps = %s, want %s", got, want)
		}
		wantUpToDate(t, "--dir", dir, "--database-url", url, "--adopt-dbup-table", journal)
	})

	t.Run("empty database", func(t *testing.T) {
		url, db := testDatabase(t)
		res, stderr, err := applyResult(t, "--dir", dir, "--database-url", url, "--adopt-dbup-table", journal)
		if err != nil {
			t.Fatalf("apply: %v\n%s", err, stderr)
		}
		if res.Verdict != schema.VerdictApplied || len(res.Steps) != 3 {
			t.Fatalf("verdict %q with %d steps, want applied with all 3", res.Verdict, len(res.Steps))
		}
		if got := len(ledger(t, db)); got != 3 {
			t.Errorf("ledger holds %d files, want 3", got)
		}
		wantUpToDate(t, "--dir", dir, "--database-url", url, "--adopt-dbup-table", journal)
	})
}

// wantUpToDate runs `schema apply` again and expects it to apply nothing: the same flags
// every run, as a script would pass them.
func wantUpToDate(t *testing.T, args ...string) {
	t.Helper()
	res, stderr, err := applyResult(t, args...)
	if err != nil || res.Verdict != schema.VerdictUpToDate || len(res.Steps) != 0 {
		t.Fatalf("second run: verdict %q with %d steps, err %v; want up-to-date with none\n%s",
			res.Verdict, len(res.Steps), err, stderr)
	}
}

// TestSchemaApplyFailureExitsNonZero: a failing statement prints the result, with the
// SQLSTATE and not the server's message (which would quote the row), and returns an error.
func TestSchemaApplyFailureExitsNonZero(t *testing.T) {
	url, _ := testDatabase(t)
	files := map[string]string{
		"0001_users.sql": applyFixture["0001_users.sql"],
		"0002_dupe.sql":  "INSERT INTO users VALUES (7, 'row-value-not-to-print'), (7, 'row-value-not-to-print');\n",
	}
	res, stderr, err := applyResult(t, "--dir", migrationDir(t, files), "--database-url", url)
	if err == nil {
		t.Fatal("err = nil, want the failed run's error")
	}
	if res.Verdict != schema.VerdictFailed || len(res.Errors) == 0 || res.Errors[0].SQLState != "23505" {
		t.Fatalf("verdict %q errors %+v, want failed with 23505", res.Verdict, res.Errors)
	}
	if out, _ := json.Marshal(res); strings.Contains(string(out)+stderr+err.Error(), "row-value-not-to-print") {
		t.Fatal("a row value reached the output")
	}
}

func TestRenderSchemaDoesNotEscapeHTML(t *testing.T) {
	cmd := newSchemaCmd()
	var out strings.Builder
	cmd.SetOut(&out)
	if err := renderSchema(cmd, map[string]string{"message": "<schema>.<table> & more"}); err != nil {
		t.Fatal(err)
	}
	if want := "{\n  \"message\": \"<schema>.<table> & more\"\n}\n"; out.String() != want {
		t.Fatalf("output = %q, want %q", out.String(), want)
	}
}

// TestSchemaApplyDestructive: a destructive pending file needs --allow-destructive, and
// without it nothing is applied, not even the additive file before it.
func TestSchemaApplyDestructive(t *testing.T) {
	url, db := testDatabase(t)
	files := map[string]string{"0001_users.sql": applyFixture["0001_users.sql"]}
	if _, _, err := applyResult(t, "--dir", migrationDir(t, files), "--database-url", url); err != nil {
		t.Fatalf("first run: %v", err)
	}
	files["0002_add.sql"] = "ALTER TABLE users ADD COLUMN name text;\n"
	files["0003_drop.sql"] = "ALTER TABLE users DROP COLUMN email;\n"
	dir := migrationDir(t, files)

	res, _, err := applyResult(t, "--dir", dir, "--database-url", url)
	if err == nil || !strings.Contains(err.Error(), "0003_drop.sql") || !strings.Contains(err.Error(), "--allow-destructive") {
		t.Fatalf("err = %v, want one naming 0003_drop.sql and --allow-destructive", err)
	}
	if strings.Contains(err.Error(), "0002_add.sql") {
		t.Errorf("err = %v, names the additive file", err)
	}
	if res.Verdict != schema.VerdictNeedsApproval || len(res.Steps) != 0 {
		t.Fatalf("verdict %q with %d steps, want needs-approval with none", res.Verdict, len(res.Steps))
	}
	if got, want := strings.Join(ledger(t, db), ","), "0001_users.sql:applied"; got != want {
		t.Fatalf("ledger = %s, want %s", got, want)
	}

	res, _, err = applyResult(t, "--dir", dir, "--database-url", url, "--allow-destructive")
	if err != nil {
		t.Fatalf("with --allow-destructive: %v", err)
	}
	if got, want := strings.Join(stepNames(res), ","), "0002_add.sql,0003_drop.sql"; got != want {
		t.Fatalf("steps = %s, want %s", got, want)
	}
}

// TestSchemaApplyEmptyDatabaseReplaysDestructive: an empty database gets every file,
// destructive ones included, without --allow-destructive.
func TestSchemaApplyEmptyDatabaseReplaysDestructive(t *testing.T) {
	url, _ := testDatabase(t)
	files := map[string]string{
		"0001_users.sql": applyFixture["0001_users.sql"],
		"0002_drop.sql":  "ALTER TABLE users DROP COLUMN email;\n",
	}
	res, stderr, err := applyResult(t, "--dir", migrationDir(t, files), "--database-url", url)
	if err != nil || res.Verdict != schema.VerdictApplied || len(res.Steps) != 2 {
		t.Fatalf("verdict %q with %d steps, err %v; want applied with both\n%s", res.Verdict, len(res.Steps), err, stderr)
	}
}

// TestSchemaApplyRefusesAnUnknownSchema: a database with objects and no ledger is refused
// without --adopt-dbup-table or --baseline.
func TestSchemaApplyRefusesAnUnknownSchema(t *testing.T) {
	url, db := testDatabase(t)
	if _, err := db.Exec(applyFixture["0001_users.sql"]); err != nil {
		t.Fatalf("setup: %v", err)
	}
	res, _, err := applyResult(t, "--dir", migrationDir(t, applyFixture), "--database-url", url)
	if err == nil || res.Verdict != schema.VerdictRefused || len(res.Steps) != 0 {
		t.Fatalf("verdict %q with %d steps, err %v; want refused with none", res.Verdict, len(res.Steps), err)
	}
}

// TestSchemaApplyBaseline: --baseline records the named file and those before it as
// applied and applies the rest.
func TestSchemaApplyBaseline(t *testing.T) {
	url, db := testDatabase(t)
	if _, err := db.Exec(applyFixture["0001_users.sql"]); err != nil {
		t.Fatalf("setup: %v", err)
	}
	dir := migrationDir(t, applyFixture)
	res, stderr, err := applyResult(t, "--dir", dir, "--database-url", url, "--baseline", "0001_users.sql")
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, stderr)
	}
	if res.Adopted == nil || res.Adopted.Baseline != "0001_users.sql" || res.Adopted.Files != 1 {
		t.Fatalf("adopted = %+v, want the baseline with one file", res.Adopted)
	}
	if got, want := strings.Join(stepNames(res), ","), "0002_index.sql,0003_seed.sql"; got != want {
		t.Fatalf("steps = %s, want %s", got, want)
	}
	wantUpToDate(t, "--dir", dir, "--database-url", url, "--baseline", "0001_users.sql")
}
