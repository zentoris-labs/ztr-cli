package schema

import (
	"reflect"
	"strings"
	"testing"
)

func TestSplit(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		want []string
		line []int // optional: the start line of each statement
	}{
		{name: "empty", sql: "", want: nil},
		{name: "comments only", sql: "-- a\n/* b; */\n-- c;\n", want: nil},
		{name: "two statements", sql: "SELECT 1;\nSELECT 2;", want: []string{"SELECT 1", "SELECT 2"}, line: []int{1, 2}},
		{name: "no trailing semicolon", sql: "SELECT 1;\n\nSELECT 2\n", want: []string{"SELECT 1", "SELECT 2"}, line: []int{1, 3}},
		{name: "empty statements dropped", sql: ";;SELECT 1;;", want: []string{"SELECT 1"}},
		{name: "leading comment not part of statement", sql: "-- why;\nSELECT 1; -- after\n", want: []string{"SELECT 1"}, line: []int{2}},
		{name: "comment inside statement kept", sql: "SELECT 1 -- one;\n, 2;", want: []string{"SELECT 1 -- one;\n, 2"}},
		{name: "nested block comment", sql: "SELECT /* a /* b; */ c; */ 1; SELECT 2", want: []string{"SELECT /* a /* b; */ c; */ 1", "SELECT 2"}},
		{name: "string with semicolon and doubled quote", sql: "SELECT 'a;''b';SELECT 2", want: []string{"SELECT 'a;''b'", "SELECT 2"}},
		{name: "plain string backslash is literal", sql: `SELECT 'a\';SELECT 2`, want: []string{`SELECT 'a\'`, "SELECT 2"}},
		{name: "E-string backslash escapes quote", sql: `SELECT E'a\';b';SELECT 2`, want: []string{`SELECT E'a\';b'`, "SELECT 2"}},
		{name: "lower-case e-string", sql: `SELECT e'\'';SELECT 2`, want: []string{`SELECT e'\''`, "SELECT 2"}},
		{name: "word ending in e is not an E-string", sql: `SELECT name'x';SELECT 2`, want: []string{`SELECT name'x'`, "SELECT 2"}},
		{name: "quoted identifier", sql: `SELECT "a;""b" FROM t;SELECT 2`, want: []string{`SELECT "a;""b" FROM t`, "SELECT 2"}},
		{
			name: "untagged dollar quote",
			sql:  "CREATE FUNCTION f() RETURNS void AS $$ BEGIN PERFORM 1; END $$ LANGUAGE plpgsql;SELECT 2",
			want: []string{"CREATE FUNCTION f() RETURNS void AS $$ BEGIN PERFORM 1; END $$ LANGUAGE plpgsql", "SELECT 2"},
		},
		{
			name: "tagged dollar quote holding $$ and another tag",
			sql:  "DO $fn$ BEGIN EXECUTE $q$SELECT 1;$q$; RAISE NOTICE '$$;'; END $fn$;SELECT 2",
			want: []string{"DO $fn$ BEGIN EXECUTE $q$SELECT 1;$q$; RAISE NOTICE '$$;'; END $fn$", "SELECT 2"},
		},
		{name: "positional parameter is not a dollar quote", sql: "PREPARE p AS SELECT $1;SELECT 2", want: []string{"PREPARE p AS SELECT $1", "SELECT 2"}},
		{name: "dollar inside identifier is not a dollar quote", sql: "SELECT a$b$ FROM t;SELECT 2", want: []string{"SELECT a$b$ FROM t", "SELECT 2"}},
		{
			name: "BEGIN ATOMIC body with CASE ... END",
			sql:  "CREATE FUNCTION f(x int) RETURNS int LANGUAGE sql\nBEGIN ATOMIC\n  SELECT CASE WHEN x > 0 THEN 1 ELSE 0 END;\n  SELECT 2;\nEND;\nSELECT 3;",
			want: []string{
				"CREATE FUNCTION f(x int) RETURNS int LANGUAGE sql\nBEGIN ATOMIC\n  SELECT CASE WHEN x > 0 THEN 1 ELSE 0 END;\n  SELECT 2;\nEND",
				"SELECT 3",
			},
			line: []int{1, 6},
		},
		{
			name: "CREATE OR REPLACE PROCEDURE BEGIN ATOMIC",
			sql:  "create or replace procedure p() language sql begin atomic insert into t values (1); end; select 1",
			want: []string{"create or replace procedure p() language sql begin atomic insert into t values (1); end", "select 1"},
		},
		{name: "a routine named begin opens no block", sql: "CREATE FUNCTION begin() RETURNS int LANGUAGE sql RETURN 1; DROP TABLE t;", want: []string{"CREATE FUNCTION begin() RETURNS int LANGUAGE sql RETURN 1", "DROP TABLE t"}},
		{name: "E-string continuation keeps escape mode", sql: "SELECT E'a'\n'b\\'' ; DROP TABLE t; --';\nSELECT 2", want: []string{"SELECT E'a'\n'b\\''", "DROP TABLE t", "SELECT 2"}},
		{name: "plain continuation stays plain", sql: "SELECT 'a'\n'b\\'' ; DROP TABLE t; --';\nSELECT 2", want: []string{"SELECT 'a'\n'b\\'' ; DROP TABLE t; --'", "SELECT 2"}},
		{name: "E-string continuation with an escaped quote", sql: "SELECT E'a'\n  -- note\n'it\\'s';SELECT 2", want: []string{"SELECT E'a'\n  -- note\n'it\\'s'", "SELECT 2"}},
		{name: "E-string continuation after a comment before the newline", sql: "SELECT E'a' -- c\n'\\'' ; DROP TABLE t; --';\nSELECT 2", want: []string{"SELECT E'a' -- c\n'\\''", "DROP TABLE t", "SELECT 2"}},
		{name: "E-string continuation after a vertical tab before the newline", sql: "SELECT E'a'\v\n'\\'' ; DROP TABLE t; --';\nSELECT 2", want: []string{"SELECT E'a'\v\n'\\''", "DROP TABLE t", "SELECT 2"}},
		{name: "case as a qualified column in BEGIN ATOMIC", sql: "CREATE FUNCTION f() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT c.case FROM c; END; DROP TABLE t;", want: []string{"CREATE FUNCTION f() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT c.case FROM c; END", "DROP TABLE t"}},
		{name: "case as a label in BEGIN ATOMIC", sql: "CREATE FUNCTION f() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT 1 AS case; END; DROP TABLE t;", want: []string{"CREATE FUNCTION f() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT 1 AS case; END", "DROP TABLE t"}},
		{name: "end as a qualified column in BEGIN ATOMIC", sql: "CREATE FUNCTION f() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT e.end FROM e; END; DROP TABLE t;", want: []string{"CREATE FUNCTION f() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT e.end FROM e; END", "DROP TABLE t"}},
		{name: "bare case label in BEGIN ATOMIC", sql: "CREATE FUNCTION g() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT 1 case; END;\nDROP TABLE t;", want: []string{"CREATE FUNCTION g() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT 1 case; END", "DROP TABLE t"}, line: []int{1, 2}},
		{name: "bare upper-case CASE label in BEGIN ATOMIC", sql: "CREATE FUNCTION g() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT 1 CASE; END;\nDROP TABLE t;", want: []string{"CREATE FUNCTION g() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT 1 CASE; END", "DROP TABLE t"}},
		{name: "bare case label in a procedure", sql: "CREATE PROCEDURE p() LANGUAGE sql BEGIN ATOMIC SELECT 1 case; END;\nDROP TABLE t;", want: []string{"CREATE PROCEDURE p() LANGUAGE sql BEGIN ATOMIC SELECT 1 case; END", "DROP TABLE t"}},
		{name: "bare case label after RETURNING", sql: "CREATE PROCEDURE p() LANGUAGE sql BEGIN ATOMIC INSERT INTO c VALUES (1) RETURNING 2 case; END;\nDROP TABLE t;", want: []string{"CREATE PROCEDURE p() LANGUAGE sql BEGIN ATOMIC INSERT INTO c VALUES (1) RETURNING 2 case; END", "DROP TABLE t"}},
		{name: "bare case labels before a comma, a paren and FROM", sql: "CREATE FUNCTION g() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT x FROM (SELECT 1 case, 2 CASE FROM c) s(case) WHERE 1 Case FROM d; END;\nDROP TABLE t;", want: []string{"CREATE FUNCTION g() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT x FROM (SELECT 1 case, 2 CASE FROM c) s(case) WHERE 1 Case FROM d; END", "DROP TABLE t"}},
		{name: "CASE expression in BEGIN ATOMIC still nests", sql: "CREATE FUNCTION g(x int) RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT CASE x WHEN 1 THEN 2 END case; END;\nDROP TABLE t;", want: []string{"CREATE FUNCTION g(x int) RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT CASE x WHEN 1 THEN 2 END case; END", "DROP TABLE t"}},
		{name: "quoted case in BEGIN ATOMIC", sql: "CREATE FUNCTION f() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT \"case\" FROM c; END; DROP TABLE t;", want: []string{"CREATE FUNCTION f() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT \"case\" FROM c; END", "DROP TABLE t"}},
		{name: "strings on one line do not continue", sql: "SELECT E'a' 'b\\';SELECT 2", want: []string{"SELECT E'a' 'b\\'", "SELECT 2"}},
		{name: "CASE outside a routine does not open a block", sql: "SELECT CASE WHEN true THEN 1 END;SELECT 2", want: []string{"SELECT CASE WHEN true THEN 1 END", "SELECT 2"}},
		{name: "semicolon inside parentheses", sql: "SELECT (1;2);SELECT 2", want: []string{"SELECT (1;2)", "SELECT 2"}},
		{name: "byte order mark skipped", sql: "\ufeffSELECT 1;", want: []string{"SELECT 1"}},
		{name: "lines counted through strings and comments", sql: "/* a\nb */ SELECT 'x\ny';\n$$\n$$;\nSELECT 3", want: []string{"SELECT 'x\ny'", "$$\n$$", "SELECT 3"}, line: []int{2, 4, 6}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Split(tc.sql)
			if err != nil {
				t.Fatalf("Split: %v", err)
			}
			var sqls []string
			var lines []int
			for _, s := range got {
				sqls = append(sqls, s.SQL)
				lines = append(lines, s.Line)
			}
			if !reflect.DeepEqual(sqls, tc.want) {
				t.Errorf("statements:\n got %q\nwant %q", sqls, tc.want)
			}
			if tc.line != nil && !reflect.DeepEqual(lines, tc.line) {
				t.Errorf("lines: got %v, want %v", lines, tc.line)
			}
			for _, s := range got {
				if !strings.Contains(tc.sql, s.SQL) {
					t.Errorf("statement %q is not a slice of the source", s.SQL)
				}
			}
		})
	}
}

func TestSplitErrors(t *testing.T) {
	cases := []struct {
		name, sql, want string
	}{
		{"unterminated string", "SELECT 1;\nSELECT 'abc", "line 2: unterminated string constant"},
		{"unterminated E-string", `SELECT E'abc\'`, "line 1: unterminated string constant"},
		{"unterminated quoted identifier", `SELECT "abc`, "line 1: unterminated quoted identifier"},
		{"unterminated block comment", "SELECT 1; /* a /* b */", "line 1: unterminated /* comment"},
		{"unterminated dollar quote", "\n\nDO $fn$ BEGIN END $$;", "line 3: unterminated dollar-quoted string"},
		{"BEGIN ATOMIC open at the end of the file", "SELECT 1;\nCREATE FUNCTION g() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT CASE WHEN true THEN 1; END;\nDROP TABLE t;", "line 2: a BEGIN ATOMIC body is not closed by END before the end of the file"},
		{"text after the END of BEGIN ATOMIC", "CREATE FUNCTION g() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT 1; END\nDROP TABLE t;", "line 2: text after the END of a BEGIN ATOMIC body; end the statement with a semicolon"},
		{"bare carriage return", "-- note\rDROP TABLE t;", "line 1: a carriage return without a line feed; use LF or CRLF line endings"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Split(tc.sql)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestSplitRunsAlone(t *testing.T) {
	cases := []struct {
		sql  string
		want bool
	}{
		{"CREATE INDEX CONCURRENTLY i ON t (a)", true},
		{"CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS i ON t (a)", true},
		{"DROP INDEX CONCURRENTLY IF EXISTS i", true},
		{"REINDEX INDEX CONCURRENTLY i", true},
		{"REINDEX (VERBOSE) TABLE CONCURRENTLY t", true},
		{"REINDEX (CONCURRENTLY) TABLE t", true},
		{"REINDEX (VERBOSE, CONCURRENTLY true) INDEX i", true},
		{"REINDEX SCHEMA s", true},
		{"REINDEX DATABASE d", true},
		{"REINDEX SYSTEM d", true},
		{"VACUUM t", true},
		{"vacuum (analyze) t", true},
		{"CREATE DATABASE d", true},
		{"DROP DATABASE d", true},
		{"CREATE TABLESPACE ts LOCATION '/x'", true},
		{"DROP TABLESPACE ts", true},
		{"ALTER SYSTEM SET work_mem = '64MB'", true},
		{"ALTER DATABASE d SET TABLESPACE ts", true},
		{"ALTER TABLE p DETACH PARTITION c CONCURRENTLY", true},
		{"CLUSTER", true},
		{"CLUSTER VERBOSE", true},
		{"ALTER TYPE mood ADD VALUE 'ok'", true},
		{"DISCARD ALL", true},
		{"ALTER TYPE e ADD VALUE $$x$$", true},
		{"CREATE SUBSCRIPTION s CONNECTION 'dbname=x' PUBLICATION p", true},
		{"DROP SUBSCRIPTION s", true},
		{"ALTER TYPE mood ADD VALUE IF NOT EXISTS 'ok' BEFORE 'sad'", true},

		{"CREATE INDEX i ON t (a)", false},
		{"REINDEX TABLE t", false},
		{"DISCARD TEMP", false},
		{"REINDEX (CONCURRENTLY false) TABLE t", false},
		{"REINDEX (CONCURRENTLY 0) TABLE t", false},
		{"REINDEX (CONCURRENTLY 'off') TABLE t", false},
		{"REINDEX (CONCURRENTLY yes) TABLE t", false},
		{"REFRESH MATERIALIZED VIEW CONCURRENTLY v", false},
		{"ALTER TABLE p DETACH PARTITION c", false},
		{"CLUSTER t USING i", false},
		{"ALTER DATABASE d SET work_mem = '64MB'", false},
		{"ALTER TYPE mood RENAME VALUE 'a' TO 'b'", false},
		{"SELECT 'CREATE INDEX CONCURRENTLY'", false},
		{"COMMENT ON TABLE t IS 'VACUUM'", false},
	}
	for _, tc := range cases {
		got, err := Split(tc.sql)
		if err != nil || len(got) != 1 {
			t.Fatalf("Split(%q) = %v, %v", tc.sql, got, err)
		}
		if got[0].RunsAlone != tc.want {
			t.Errorf("%q: RunsAlone = %v, want %v", tc.sql, got[0].RunsAlone, tc.want)
		}
	}
}

// FuzzAnalyzeFile checks that no input panics the checks and that every statement is an
// exact, in-order slice of its file.
func FuzzAnalyzeFile(f *testing.F) {
	for _, tc := range analyzeCases {
		if len(tc.sql) < 4096 {
			f.Add(tc.sql)
		}
	}
	f.Add("CREATE FUNCTION f() BEGIN ATOMIC SELECT CASE WHEN true THEN 1 END; END; ALTER TABLE t ADD")
	f.Fuzz(func(t *testing.T, sql string) {
		AnalyzeFile("001.sql", []byte(sql))
		stmts, err := Split(sql)
		if err != nil {
			return
		}
		at := 0
		for _, s := range stmts {
			i := strings.Index(sql[at:], s.SQL)
			if s.SQL == "" || i < 0 {
				t.Fatalf("statement %q is not a slice after offset %d", s.SQL, at)
			}
			at += i + len(s.SQL)
		}
	})
}

// TestConcurrentIndex: only statements that take no stronger lock than SHARE UPDATE
// EXCLUSIVE on their table get the concurrent lock timeout.
func TestConcurrentIndex(t *testing.T) {
	for sql, want := range map[string]bool{
		"CREATE INDEX CONCURRENTLY i ON t (a)":                      true,
		"create unique index concurrently if not exists i ON t (a)": true,
		"DROP INDEX CONCURRENTLY IF EXISTS i":                       true,
		"REINDEX INDEX CONCURRENTLY i":                              true,
		"REINDEX TABLE CONCURRENTLY t":                              true,
		"REINDEX (VERBOSE) TABLE CONCURRENTLY t":                    true,
		"REINDEX (CONCURRENTLY) INDEX i":                            true,
		"REINDEX SCHEMA CONCURRENTLY s":                             true,
		"REINDEX (CONCURRENTLY false) INDEX i":                      false,
		// PostgreSQL's boolean option values: the bare option, true, on and the integer 1
		// (as a word, a 'string' or a "quoted name", any case) are on; false, off and 0 are
		// off; the last occurrence wins. Any other value is rejected by the server, so the
		// statement never runs concurrently: not concurrent.
		"REINDEX (CONCURRENTLY 0) INDEX i":                   false,
		"REINDEX (CONCURRENTLY 00) INDEX i":                  false,
		"REINDEX (CONCURRENTLY OFF) INDEX i":                 false,
		"REINDEX (CONCURRENTLY 'false') INDEX i":             false,
		"REINDEX (CONCURRENTLY 'Off') INDEX i":               false,
		`REINDEX (CONCURRENTLY "off") INDEX i`:               false,
		"REINDEX (CONCURRENTLY yes) INDEX i":                 false,
		"REINDEX (CONCURRENTLY '1') INDEX i":                 false,
		"REINDEX (CONCURRENTLY 2) INDEX i":                   false,
		"REINDEX (CONCURRENTLY 1.0) INDEX i":                 false,
		"REINDEX (CONCURRENTLY, CONCURRENTLY false) INDEX i": false,
		"REINDEX (TABLESPACE concurrently) INDEX i":          false,
		"REINDEX (CONCURRENTLY false, CONCURRENTLY) INDEX i": true,
		"REINDEX (":                                                    false,
		"REINDEX (CONCURRENTLY":                                        true,
		"REINDEX (CONCURRENTLY 1) INDEX i":                             true,
		"REINDEX (concurrently on) INDEX i":                            true,
		"REINDEX (CONCURRENTLY 'TRUE') INDEX i":                        true,
		"REINDEX (VERBOSE, CONCURRENTLY true, TABLESPACE ts) INDEX i":  true,
		"REINDEX INDEX i":                                              false,
		"CREATE INDEX i ON t (a)":                                      false,
		"DROP INDEX i":                                                 false,
		"ALTER TABLE p DETACH PARTITION p1 CONCURRENTLY":               false,
		"REFRESH MATERIALIZED VIEW CONCURRENTLY v":                     false,
		"SELECT 'CREATE INDEX CONCURRENTLY i ON t (a)'":                false,
		"CREATE INDEX /* CONCURRENTLY */ i ON t (a)":                   false,
		"COMMENT ON INDEX i IS 'built with CREATE INDEX CONCURRENTLY'": false,
	} {
		got, err := Split(sql)
		if err != nil || len(got) != 1 {
			t.Fatalf("Split(%q) = %v, %v", sql, got, err)
		}
		if c := concurrentIndex(got[0].tokens); c != want {
			t.Errorf("concurrentIndex(%q) = %v, want %v", sql, c, want)
		}
	}
}
