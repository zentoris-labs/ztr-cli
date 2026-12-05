package schema

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const noTx = "-- zentoris:txmode none\n"

// analyzeCase is one AnalyzeFile fixture. Each want list holds the rule ids expected in
// that list of the report, in order; nil means the list must be empty.
type analyzeCase struct {
	name        string
	file        string // defaults to "001_test.sql"
	sql         string
	nonTx       bool // want Transactional false
	refusals    []string
	destructive []string
	hazards     []string
	lint        []string
}

var analyzeCases = []analyzeCase{
	// Splitting and the directive.
	{name: "plain transactional file", sql: "CREATE TABLE t (id int);\nINSERT INTO t VALUES (1);"},
	{name: "unterminated string refused", sql: "SELECT 'x;", refusals: []string{ruleSyntax}},
	{name: "zentoris directive", sql: noTx + "VACUUM t;", nonTx: true},
	{name: "atlas directive", sql: "-- atlas:txmode none\n\nVACUUM t;", nonTx: true},
	{name: "directive after other header comments", sql: "-- Vacuum.\n-- zentoris:txmode none\nVACUUM t;", nonTx: true},
	{name: "CREATE INDEX CONCURRENTLY IF NOT EXISTS is not re-runnable", sql: noTx + "CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS i ON t (a);", nonTx: true, lint: []string{ruleNotRerunnable}},
	{name: "directive after the first statement is ignored", sql: "SELECT 1;\n-- zentoris:txmode none\nSELECT 2;", lint: []string{ruleDirectivePlace}},
	{name: "directive in a block comment does not count", sql: "/* zentoris:txmode none */\nCREATE INDEX CONCURRENTLY i ON t (a);", refusals: []string{ruleNonTransactional}},
	{name: "unknown txmode value refused", sql: "-- atlas:txmode file\nSELECT 1;", refusals: []string{ruleTxmodeValue}},
	{name: "empty txmode value refused", sql: "-- zentoris:txmode\nSELECT 1;", refusals: []string{ruleTxmodeValue}},
	{name: "comment-only file", sql: "-- nothing yet\n", lint: []string{ruleEmptyFile}},
	{name: "temp table in a txmode none file", sql: noTx + "CREATE TEMP TABLE IF NOT EXISTS s (id int);\nCREATE GLOBAL TEMPORARY TABLE IF NOT EXISTS g (id int);\nVACUUM t;", nonTx: true, lint: []string{ruleTempTable, ruleTempTable}},
	{name: "temp table in a transactional file", sql: "CREATE TEMP TABLE s (id int);\nCREATE TABLE temp (id int);"},

	// Non-transactional statements in a transactional file.
	{name: "CONCURRENTLY only in a comment is accepted", sql: "-- Build it CONCURRENTLY later.\nCREATE INDEX i ON new_t (a); /* not CONCURRENTLY */", hazards: []string{ruleIndexLocks}},
	{name: "CONCURRENTLY only in strings and dollar bodies is accepted", sql: "COMMENT ON TABLE t IS 'CREATE INDEX CONCURRENTLY';\nDO $$ BEGIN RAISE NOTICE 'VACUUM'; END $$;\nCREATE FUNCTION f() RETURNS text LANGUAGE sql AS $fn$ SELECT 'DROP INDEX CONCURRENTLY x' $fn$;", destructive: []string{ruleDoBlock}, lint: []string{ruleOpaqueBody}},
	{name: "real CREATE INDEX CONCURRENTLY refused", sql: "CREATE INDEX CONCURRENTLY i ON t (a);", refusals: []string{ruleNonTransactional}},
	{name: "real DROP INDEX CONCURRENTLY refused", sql: "DROP INDEX CONCURRENTLY IF EXISTS i;", refusals: []string{ruleNonTransactional}},
	{name: "VACUUM refused", sql: "VACUUM ANALYZE t;", refusals: []string{ruleNonTransactional}},
	{name: "CREATE DATABASE refused", sql: "CREATE DATABASE other;", refusals: []string{ruleNonTransactional}},
	{name: "REFRESH CONCURRENTLY is allowed in a transaction", sql: "REFRESH MATERIALIZED VIEW CONCURRENTLY v;"},
	{name: "the same statements in a txmode none file", sql: noTx + "CREATE INDEX CONCURRENTLY IF NOT EXISTS i ON t (a);\nVACUUM ANALYZE t;", nonTx: true, lint: []string{ruleNotRerunnable}},
	{name: "transaction control refused", sql: "BEGIN;\nCREATE TABLE t (id int);\nCOMMIT;", refusals: []string{ruleTxControl, ruleTxControl}},
	{name: "transaction control refused in a txmode none file too", sql: noTx + "START TRANSACTION;\nROLLBACK;", nonTx: true, refusals: []string{ruleTxControl, ruleTxControl}},
	{name: "BEGIN ATOMIC is not transaction control", sql: "CREATE FUNCTION f() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT 1; END;"},

	// ALTER TYPE ... ADD VALUE.
	{name: "enum label added and used in one transactional file warns", sql: "ALTER TYPE mood ADD VALUE 'ok';\nUPDATE person SET m = 'ok' WHERE m = 'fine';", lint: []string{ruleEnumValueUsed}},
	{name: "enum label in a later COMMENT only warns", sql: "ALTER TYPE mood ADD VALUE 'ok';\nCOMMENT ON TYPE mood IS 'ok';\nINSERT INTO t VALUES ('ok');", lint: []string{ruleEnumValueUsed}},
	{name: "enum label named by another ADD VALUE is not a use", sql: "ALTER TYPE mood ADD VALUE 'b1';\nALTER TYPE mood ADD VALUE 'c1' AFTER 'b1';"},
	{name: "the same label added to two types is not a use", sql: "ALTER TYPE a ADD VALUE 'x';\nALTER TYPE b ADD VALUE 'x';"},
	{name: "enum label added and not used is accepted", sql: "ALTER TYPE mood ADD VALUE 'ok';\nCREATE TABLE t (id int);"},
	{name: "enum label used before it is added is not this rule", sql: "UPDATE person SET m = 'ok' WHERE id = 1;\nALTER TYPE mood ADD VALUE 'ok';"},
	{name: "enum label in a comment is not a use", sql: "ALTER TYPE mood ADD VALUE 'ok';\nSELECT 1; -- 'ok'"},
	{name: "enum label used in a txmode none file is accepted", sql: noTx + "ALTER TYPE mood ADD VALUE IF NOT EXISTS 'ok';\nUPDATE person SET m = 'ok' WHERE m = 'fine';", nonTx: true},

	// Destructive changes.
	{name: "DROP TABLE", sql: "DROP TABLE IF EXISTS t;", destructive: []string{ruleDropTable}},
	{name: "DROP SCHEMA", sql: "DROP SCHEMA s CASCADE;", destructive: []string{ruleDropSchema}},
	{name: "DROP COLUMN", sql: `ALTER TABLE "public"."t" DROP COLUMN c;`, destructive: []string{ruleDropColumn}},
	{name: "DROP column without the COLUMN keyword", sql: "ALTER TABLE t DROP c, DROP CONSTRAINT k;", destructive: []string{ruleDropColumn}},
	{name: "DROP CONSTRAINT is not destructive", sql: "ALTER TABLE t DROP CONSTRAINT k;"},
	{name: "TRUNCATE", sql: "TRUNCATE t;", destructive: []string{ruleTruncate}},
	{name: "DELETE without WHERE", sql: "DELETE FROM t;", destructive: []string{ruleDeleteAll}},
	{name: "DELETE with WHERE", sql: "DELETE FROM t WHERE id IN (SELECT id FROM u);"},
	{name: "DELETE without WHERE in a CTE", sql: "WITH d AS (DELETE FROM t RETURNING id) SELECT count(*) FROM d WHERE true;", destructive: []string{ruleDeleteAll}},
	{name: "WHERE inside parentheses does not qualify a DELETE", sql: "DELETE FROM t USING (SELECT 1 AS x WHERE true) s;", destructive: []string{ruleDeleteAll}},
	{name: "DELETE in a string is not destructive", sql: "SELECT 'DELETE FROM t';"},
	{name: "column type change", sql: "ALTER TABLE t ALTER COLUMN c TYPE bigint;", destructive: []string{ruleColumnType}, hazards: []string{ruleTypeRewrite}},
	{name: "column type change with SET DATA", sql: "ALTER TABLE t ALTER c SET DATA TYPE varchar(10) USING left(c, 10);", destructive: []string{ruleColumnType}, hazards: []string{ruleTypeRewrite}},
	{name: "DROP INDEX is not destructive", sql: "DROP INDEX i;", hazards: []string{ruleDropIndexLocks}},
	{name: "DROP ... CASCADE of any object", sql: "DROP TYPE mood CASCADE;\nDROP DOMAIN IF EXISTS d CASCADE;\nDROP FUNCTION f() CASCADE;\nDROP VIEW v, w CASCADE;\nDROP TRIGGER tr ON t CASCADE;",
		destructive: []string{ruleDropCascade, ruleDropCascade, ruleDropCascade, ruleDropCascade, ruleDropCascade}},
	{name: "DROP TABLE ... CASCADE is one finding", sql: "DROP TABLE t CASCADE;", destructive: []string{ruleDropTable}},
	{name: "DROP without CASCADE of an object holding no data", sql: "DROP TYPE mood;\nDROP DOMAIN d RESTRICT;\nDROP FUNCTION f();\nDROP VIEW v;\nDROP TRIGGER tr ON t;"},
	{name: "DROP EXTENSION", sql: "DROP EXTENSION IF EXISTS hstore;\nDROP EXTENSION hstore CASCADE;", destructive: []string{ruleDropExtension, ruleDropExtension}},
	{name: "DROP OWNED", sql: "DROP OWNED BY app_role;", destructive: []string{ruleDropOwned}},
	{name: "DROP MATERIALIZED VIEW", sql: "DROP MATERIALIZED VIEW IF EXISTS mv;", destructive: []string{ruleDropMatView}},
	{name: "DROP SEQUENCE", sql: "DROP SEQUENCE s;", destructive: []string{ruleDropSequence}},
	{name: "DROP DATABASE", sql: noTx + "DROP DATABASE IF EXISTS other;", nonTx: true, destructive: []string{ruleDropDatabase}},
	{name: "UPDATE without WHERE", sql: "UPDATE users SET email = NULL;\nUPDATE ONLY t SET c = 1 RETURNING id;", destructive: []string{ruleUpdateAll, ruleUpdateAll}},
	{name: "UPDATE with WHERE", sql: "UPDATE t SET c = 1 WHERE id = 1;\nUPDATE t SET c = u.c FROM u WHERE u.id = t.id;"},
	{name: "WHERE inside parentheses does not qualify an UPDATE", sql: "UPDATE t SET c = (SELECT max(a) FROM u WHERE u.id = 1);", destructive: []string{ruleUpdateAll}},
	{name: "UPDATE without WHERE in a CTE", sql: "WITH u AS (UPDATE t SET c = 1 RETURNING id) SELECT count(*) FROM u WHERE true;", destructive: []string{ruleUpdateAll}},
	{name: "UPDATE without WHERE after a CTE", sql: "WITH x AS (SELECT 1 AS v) UPDATE t SET c = (SELECT v FROM x);", destructive: []string{ruleUpdateAll}},
	{name: "UPDATE as a keyword elsewhere is not an UPDATE", sql: "INSERT INTO t VALUES (1) ON CONFLICT (id) DO UPDATE SET c = excluded.c;\n" +
		"SELECT * FROM t FOR UPDATE;\nSELECT * FROM t FOR NO KEY UPDATE;\n" +
		"CREATE TRIGGER tr BEFORE INSERT OR UPDATE ON t FOR EACH ROW EXECUTE FUNCTION f();\nCREATE TRIGGER tu AFTER UPDATE OF c ON t FOR EACH ROW EXECUTE FUNCTION f();\n" +
		"GRANT SELECT, UPDATE ON t TO r;\nREVOKE UPDATE ON t FROM r;\nCREATE POLICY p ON t FOR UPDATE USING (true);\n" +
		"CREATE RULE r AS ON UPDATE TO t DO INSTEAD (UPDATE u SET c = 1);\n" +
		"CREATE FUNCTION g() RETURNS void LANGUAGE sql BEGIN ATOMIC UPDATE t SET c = 1; END;\n" +
		"ALTER TABLE t ADD CONSTRAINT f FOREIGN KEY (u) REFERENCES u (id) ON UPDATE CASCADE ON DELETE CASCADE NOT VALID;\n" +
		"SELECT 'UPDATE t SET c = 1';"},
	{name: "composite type attribute change", sql: "ALTER TYPE comp DROP ATTRIBUTE IF EXISTS a;\nALTER TYPE comp ALTER ATTRIBUTE b SET DATA TYPE bigint, ADD ATTRIBUTE c int;",
		destructive: []string{ruleTypeAttribute, ruleTypeAttribute}},
	{name: "composite type attribute added", sql: "ALTER TYPE comp ADD ATTRIBUTE c int;\nALTER TYPE comp RENAME ATTRIBUTE c TO d;"},
	{name: "DROP CONSTRAINT ... CASCADE drops what depends on the constraint", sql: "ALTER TABLE t DROP CONSTRAINT t_pkey CASCADE;\n" +
		"ALTER TABLE ONLY t DROP CONSTRAINT IF EXISTS k CASCADE, ADD COLUMN c int;\nALTER DOMAIN d DROP CONSTRAINT c CASCADE;",
		destructive: []string{ruleDropCascade, ruleDropCascade, ruleDropCascade}},
	{name: "DROP CONSTRAINT without CASCADE", sql: "ALTER TABLE t DROP CONSTRAINT k RESTRICT;\nALTER DOMAIN d DROP CONSTRAINT IF EXISTS c;"},
	{name: "a data-modifying WITH in a query that creates a table or view", sql: "CREATE TABLE x AS WITH u AS (UPDATE t SET c = 1 RETURNING id) SELECT * FROM u;\n" +
		"CREATE UNLOGGED TABLE y (id) WITH (fillfactor = 70) AS WITH u AS (UPDATE t SET c = 1 RETURNING id) SELECT * FROM u;\n" +
		"CREATE MATERIALIZED VIEW mv AS WITH u AS (UPDATE t SET c = 1 RETURNING id) SELECT * FROM u;\n" +
		"WITH u AS (UPDATE t SET c = 1 RETURNING id) SELECT * INTO z FROM u;",
		destructive: []string{ruleUpdateAll, ruleUpdateAll, ruleUpdateAll, ruleUpdateAll}},
	{name: "a query that creates a table from rows it locks", sql: "CREATE TABLE x AS SELECT * FROM t FOR UPDATE;\nCREATE TABLE y AS WITH u AS (UPDATE t SET c = 1 WHERE id = 1 RETURNING id) SELECT * FROM u;"},
	{name: "EXPLAIN of an UPDATE without WHERE", sql: "EXPLAIN ANALYZE UPDATE t SET c = 1;\nEXPLAIN (ANALYZE, BUFFERS) UPDATE t SET c = 1;\n" +
		"EXPLAIN ANALYZE VERBOSE WITH x AS (SELECT 1) UPDATE t SET c = 2;\nEXPLAIN UPDATE t SET c = 3;",
		destructive: []string{ruleUpdateAll, ruleUpdateAll, ruleUpdateAll, ruleUpdateAll}},
	{name: "EXPLAIN of an UPDATE with WHERE", sql: "EXPLAIN ANALYZE UPDATE t SET c = 1 WHERE id = 1;"},
	{name: "PREPARE of an UPDATE without WHERE", sql: "PREPARE p AS UPDATE t SET c = 1;\nPREPARE q (int, text) AS WITH x AS (SELECT 1) UPDATE t SET c = $1;",
		destructive: []string{ruleUpdateAll, ruleUpdateAll}},
	{name: "PREPARE of an UPDATE with WHERE", sql: "PREPARE p (int) AS UPDATE t SET c = 1 WHERE id = $1;\nPREPARE q AS SELECT 1;"},
	{name: "UPDATE after a recursive WITH with SEARCH or CYCLE", sql: "WITH RECURSIVE r (n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM r WHERE n < 3) SEARCH DEPTH FIRST BY n SET ord UPDATE t SET c = 1;\n" +
		"WITH RECURSIVE r (n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM r WHERE n < 3) CYCLE n SET is_cycle USING path UPDATE t SET c = 1;\n" +
		"WITH RECURSIVE r (n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM r WHERE n < 3) CYCLE n SET is_cycle TO true DEFAULT false USING path UPDATE t SET c = 1;",
		destructive: []string{ruleUpdateAll, ruleUpdateAll, ruleUpdateAll}},
	{name: "UPDATE after a WITH inside parentheses", sql: "COPY (WITH x AS (SELECT 1) UPDATE t SET c = 1 RETURNING id) TO STDOUT;\n" +
		"WITH outer_q AS (WITH x AS (SELECT 1) UPDATE t SET c = 2 RETURNING id) SELECT * FROM outer_q;",
		destructive: []string{ruleUpdateAll, ruleUpdateAll}},
	{name: "UPDATE as a keyword after a WITH is not an UPDATE", sql: "WITH x AS (SELECT 1) SELECT * FROM t FOR UPDATE;\nWITH x AS (SELECT 1) SELECT * FROM t FOR NO KEY UPDATE OF t;\n" +
		"WITH x AS (SELECT 1 AS id) INSERT INTO t SELECT id FROM x ON CONFLICT (id) DO UPDATE SET c = 1;\n" +
		"WITH x AS (SELECT 1 AS id) UPDATE t SET c = 1 WHERE id IN (SELECT id FROM x);"},
	{name: "MERGE that updates or deletes", sql: "MERGE INTO t USING s ON t.id = s.id WHEN MATCHED THEN UPDATE SET c = s.c;\n" +
		"MERGE INTO t USING s ON t.id = s.id WHEN MATCHED AND s.gone THEN DELETE WHEN NOT MATCHED THEN INSERT VALUES (s.id);\n" +
		"MERGE INTO t USING s ON t.id = s.id WHEN NOT MATCHED BY SOURCE THEN DO NOTHING;\n" +
		"WITH s AS (SELECT 1 AS id) MERGE INTO t USING s ON t.id = s.id WHEN MATCHED THEN DELETE;\n" +
		"EXPLAIN ANALYZE MERGE INTO t USING s ON t.id = s.id WHEN MATCHED THEN UPDATE SET c = 1;",
		destructive: []string{ruleMergeChange, ruleMergeChange, ruleMergeChange, ruleMergeChange, ruleMergeChange}},
	{name: "MERGE that only inserts", sql: "MERGE INTO t USING s ON t.id = s.id WHEN NOT MATCHED THEN INSERT VALUES (s.id) WHEN MATCHED THEN DO NOTHING;\n" +
		"CREATE FUNCTION g() RETURNS void LANGUAGE sql BEGIN ATOMIC MERGE INTO t USING s ON t.id = s.id WHEN MATCHED THEN DELETE; END;"},
	{name: "additive file", sql: "CREATE TABLE t (id int PRIMARY KEY);\nALTER TABLE t ADD COLUMN c text;"},

	// Lock hazards.
	{name: "CREATE INDEX on an existing table", sql: "CREATE UNIQUE INDEX i ON ONLY s.t (a);", hazards: []string{ruleIndexLocks}},
	{name: "CREATE INDEX on a table created in the same file", sql: "CREATE TABLE s.t (a int);\nCREATE INDEX i ON s.t (a);"},
	{name: "quoted qualified table created in the same file", sql: `CREATE TABLE "public"."T" (a int);` + "\n" + `CREATE INDEX i ON public."T" (a);` + "\n" + `ALTER TABLE "public"."T" ADD CONSTRAINT f FOREIGN KEY (a) REFERENCES u (id);`},
	{name: "CREATE TABLE IF NOT EXISTS does not count as created", sql: "CREATE TABLE IF NOT EXISTS t (a int);\nCREATE INDEX i ON t (a);", hazards: []string{ruleIndexLocks}},
	{name: "another schema's table of the same name is not the created one", sql: "CREATE TABLE public.u2 (a int);\nCREATE INDEX i ON staging.u2 (a);\nCREATE INDEX j ON u2 (a);", hazards: []string{ruleIndexLocks, ruleIndexLocks}},
	{name: "folded name differs from quoted name", sql: `CREATE TABLE "T" (a int);` + "\nCREATE INDEX i ON T (a);", hazards: []string{ruleIndexLocks}},
	{name: "REINDEX", sql: "REINDEX TABLE t;", hazards: []string{ruleReindexLocks}},
	{name: "REINDEX with the CONCURRENTLY option refused", sql: "REINDEX (CONCURRENTLY) TABLE t;", refusals: []string{ruleNonTransactional}},
	{name: "REINDEX with the CONCURRENTLY option in a txmode none file", sql: noTx + "REINDEX (CONCURRENTLY) TABLE t;", nonTx: true},
	{name: "foreign key without NOT VALID", sql: "ALTER TABLE t ADD CONSTRAINT f FOREIGN KEY (u) REFERENCES u (id);", hazards: []string{ruleConstraintValidates}},
	{name: "check without NOT VALID", sql: "ALTER TABLE t ADD CHECK (a > 0);", hazards: []string{ruleConstraintValidates}},
	{name: "foreign key NOT VALID", sql: "ALTER TABLE t ADD CONSTRAINT f FOREIGN KEY (u) REFERENCES u (id) NOT VALID;\nALTER TABLE t VALIDATE CONSTRAINT f;"},
	{name: "unique constraint builds an index", sql: "ALTER TABLE t ADD CONSTRAINT k UNIQUE (a);", hazards: []string{ruleConstraintIndex}},
	{name: "primary key USING INDEX", sql: "ALTER TABLE t ADD CONSTRAINT k PRIMARY KEY USING INDEX i;"},
	{name: "column with UNIQUE builds an index", sql: "ALTER TABLE t ADD COLUMN c int UNIQUE;", hazards: []string{ruleConstraintIndex}},
	{name: "SET NOT NULL", sql: "ALTER TABLE t ALTER COLUMN c SET NOT NULL;", hazards: []string{ruleSetNotNull}},
	{name: "stored generated column", sql: "ALTER TABLE t ADD COLUMN c int GENERATED ALWAYS AS (a * 2) STORED;", hazards: []string{ruleTableRewrite}},
	{name: "VACUUM FULL", sql: noTx + "VACUUM (FULL) t;", nonTx: true, hazards: []string{ruleTableRewrite}},
	{name: "VACUUM FULL off", sql: noTx + "VACUUM (FULL false) t;", nonTx: true},
	{name: "VACUUM FULL off in other spellings", sql: noTx + "VACUUM (FULL 0) t;\nVACUUM (FULL 'off', VERBOSE) t;\nVACUUM (FULL, FULL false) t;", nonTx: true},
	{name: "VACUUM FULL with a value the server rejects still warns", sql: noTx + "VACUUM (FULL yes) t;", nonTx: true, hazards: []string{ruleTableRewrite}},
	{name: "REINDEX with the CONCURRENTLY option off blocks writes", sql: "REINDEX (CONCURRENTLY 0) TABLE t;\nREINDEX (CONCURRENTLY 'false') INDEX i;\nREINDEX (CONCURRENTLY yes) INDEX i;",
		hazards: []string{ruleReindexLocks, ruleReindexLocks, ruleReindexLocks}},
	{name: "CLUSTER", sql: "CLUSTER t USING i;", hazards: []string{ruleTableRewrite}},
	{name: "REFRESH MATERIALIZED VIEW", sql: "REFRESH MATERIALIZED VIEW v;", hazards: []string{ruleRefreshLocks}},
	{name: "LOCK TABLE", sql: "LOCK TABLE t IN ACCESS EXCLUSIVE MODE;", hazards: []string{ruleExplicitLock}},
	{name: "hazard keywords in strings do not count", sql: "SELECT 'LOCK TABLE t', 'SET NOT NULL';"},

	// Re-runnability of a txmode none file.
	{
		name: "re-runnable txmode none file",
		sql: noTx + "DROP INDEX CONCURRENTLY IF EXISTS j;\n" +
			"CREATE OR REPLACE VIEW v AS SELECT 1;\nALTER TABLE t ADD COLUMN IF NOT EXISTS c int, DROP COLUMN IF EXISTS d;\n" +
			"INSERT INTO k VALUES (1) ON CONFLICT DO NOTHING;\nUPDATE t SET c = 1;",
		nonTx:       true,
		destructive: []string{ruleDropColumn, ruleUpdateAll},
	},
	{
		name: "statements a retry cannot repeat",
		sql: noTx + "CREATE INDEX CONCURRENTLY i ON t (a);\nDROP TABLE t2;\nINSERT INTO k VALUES (1);\n" +
			"ALTER TABLE t ADD COLUMN c int;\nALTER TABLE t ADD CONSTRAINT k CHECK (a > 0) NOT VALID;\n" +
			"ALTER TABLE t DROP CONSTRAINT k2;\nALTER TABLE t RENAME TO u;\nALTER TYPE mood ADD VALUE 'ok';",
		nonTx:       true,
		destructive: []string{ruleDropTable},
		lint: []string{ruleNotRerunnable, ruleNotRerunnable, ruleNotRerunnable, ruleNotRerunnable,
			ruleNotRerunnable, ruleNotRerunnable, ruleNotRerunnable, ruleNotRerunnable},
	},
	{name: "re-runnability is not checked in a transactional file", sql: "CREATE TABLE t (id int);\nINSERT INTO t VALUES (1);"},

	// Statements refused in any file.
	{name: "psql meta-command", sql: "\\connect other\nSELECT 1;", refusals: []string{ruleMetaCommand}},
	{name: "COPY FROM STDIN", sql: "COPY t (a) FROM STDIN;", refusals: []string{ruleCopyStdin}},
	{name: "COPY TO STDOUT is allowed", sql: "COPY t TO STDOUT;"},
	{name: "session SET in a txmode none file", sql: noTx + "SET search_path = app;\nSET SESSION work_mem = '64MB';\nRESET ALL;\nSET ROLE app;\nSET SESSION AUTHORIZATION app;\nSET SESSION CHARACTERISTICS AS TRANSACTION READ ONLY;", nonTx: true,
		refusals: []string{ruleSessionSetting, ruleSessionSetting, ruleSessionSetting, ruleSessionSetting, ruleSessionSetting, ruleSessionSetting}},
	{name: "set_config for the session in a txmode none file", sql: noTx + "SELECT set_config('search_path', 'app', false);\nSELECT pg_catalog.set_config('role', 'x', false);\nCREATE TABLE IF NOT EXISTS t AS SELECT \"set_config\"('work_mem', '1MB', 0 = 1);\nSELECT set_config('a.b', 'c', is_local => true);\nSELECT set_config('a.b', set_config('a.c', 'd', false), true);", nonTx: true,
		refusals: []string{ruleSessionSetting, ruleSessionSetting, ruleSessionSetting, ruleSessionSetting, ruleSessionSetting}},
	{name: "set_config for the transaction in a txmode none file", sql: noTx + "SELECT set_config('search_path', 'app', true);\nSELECT pg_catalog.set_config('a.b', 'x(1, 2)', TRUE), set_config(lower('A.B'), 'y', true);", nonTx: true},
	{name: "set_config for the session in a transactional file", sql: "SELECT set_config('search_path', 'app', false);"},
	{name: "transaction-scoped SET in a txmode none file", sql: noTx + "SET LOCAL search_path = app;\nSET TRANSACTION READ WRITE;\nSET CONSTRAINTS ALL DEFERRED;", nonTx: true},
	{name: "session SET in a transactional file", sql: "SET search_path = app;\nSET ROLE app;\nRESET ROLE;"},
	{name: "SET standard_conforming_strings", sql: "SET standard_conforming_strings = on;", refusals: []string{ruleStringsSetting}},
	{name: "SET LOCAL and SESSION standard_conforming_strings", sql: "SET LOCAL standard_conforming_strings TO off;\nSET SESSION standard_conforming_strings = on;", refusals: []string{ruleStringsSetting, ruleStringsSetting}},
	{name: "set_config of standard_conforming_strings", sql: "SELECT set_config('standard_conforming_strings', 'off', false);", refusals: []string{ruleStringsSetting}},
	{name: "SET of the quoted setting name", sql: `SET "standard_conforming_strings" = off;`, refusals: []string{ruleStringsSetting}},
	{name: "set_config with a dollar-quoted name", sql: "SELECT set_config($$standard_conforming_strings$$, 'off', false);", refusals: []string{ruleStringsSetting}},
	{name: "UPDATE of pg_settings", sql: "UPDATE pg_settings SET setting = 'off' WHERE name = 'standard_conforming_strings';", refusals: []string{ruleStringsSetting}},
	{name: "UPDATE ONLY of a qualified pg_settings", sql: "UPDATE ONLY pg_catalog.PG_SETTINGS SET setting = 'x' WHERE name = 'work_mem';", refusals: []string{ruleStringsSetting}},
	{name: "UPDATE of pg_settings inside a WITH", sql: "WITH s AS (UPDATE \"pg_settings\" SET setting = 'off' WHERE name = 'standard_conforming_strings' RETURNING 1) SELECT * FROM s;", refusals: []string{ruleStringsSetting}},
	{name: "reading pg_settings is allowed", sql: "SELECT setting FROM pg_settings WHERE name = 'standard_conforming_strings' FOR UPDATE OF pg_settings;"},
	{name: "BEGIN ATOMIC left open is refused", sql: "CREATE FUNCTION g() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT 1 case; SELECT CASE WHEN true THEN 1;\nDROP TABLE t;", refusals: []string{ruleSyntax}},
	{name: "text after a BEGIN ATOMIC END is refused", sql: "CREATE FUNCTION g() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT 1; END DROP TABLE t;", refusals: []string{ruleSyntax}},
	{name: "bare case label in BEGIN ATOMIC does not hide a DROP", sql: "CREATE FUNCTION g() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT 1 case; END;\nDROP TABLE t;", destructive: []string{ruleDropTable}},
	{name: "backslash inside a statement", sql: "SELECT 1 \\gexec\nSELECT 2;", refusals: []string{ruleMetaCommand}},
	{name: "dollar-quoted enum label used later warns", sql: "ALTER TYPE mood ADD VALUE $$ok$$;\nUPDATE person SET m = 'ok' WHERE id = 1;", lint: []string{ruleEnumValueUsed}},
	{name: "standard_conforming_strings in a string is not a SET", sql: "SELECT 'SET standard_conforming_strings = off';"},
	{name: "DO block body is opaque", sql: "DO $body$ BEGIN DROP TABLE t; END $body$;", destructive: []string{ruleDoBlock}, lint: []string{ruleOpaqueBody}},

	// The header.
	{name: "block comment before the directive ends the header", sql: "/* license */\n-- zentoris:txmode none\nCREATE INDEX CONCURRENTLY IF NOT EXISTS i ON t (a);", refusals: []string{ruleNonTransactional}, lint: []string{ruleDirectivePlace}},
	{name: "non-ASCII space in the header", sql: "--\u00a0zentoris:txmode none\nSELECT 1;", nonTx: true, refusals: []string{ruleHeaderChar}},
	{name: "two byte order marks", sql: "\ufeff\ufeff-- zentoris:txmode none\nSELECT 1;", refusals: []string{ruleHeaderChar}, lint: []string{ruleDirectivePlace}},

	// Name and content.
	{name: "name without .sql", file: "001.txt", sql: "SELECT 1;", refusals: []string{ruleFileName}},
	{name: "name with a path", file: "a/001.sql", sql: "SELECT 1;", refusals: []string{ruleFileName}},
	{name: "hidden name", file: ".001.sql", sql: "SELECT 1;", refusals: []string{ruleFileName}},
	{name: "name with a space", file: "001 init.sql", sql: "SELECT 1;", refusals: []string{ruleFileName}},
	{name: "upper-case extension", file: "001.SQL", sql: "SELECT 1;", refusals: []string{ruleFileName}},
	{name: "non-ASCII name", file: "001_\u00e9.sql", sql: "SELECT 1;", refusals: []string{ruleFileName}},
	{name: "name over 255 bytes", file: strings.Repeat("a", 252) + ".sql", sql: "SELECT 1;", refusals: []string{ruleFileName}},
	{name: "longest name", file: strings.Repeat("a", 251) + ".sql", sql: "SELECT 1;"},
	{name: "bare carriage return", sql: "-- note\rDROP TABLE t;", refusals: []string{ruleSyntax}},
	{name: "NUL byte", sql: "SELECT 1;\x00", refusals: []string{ruleFileContent}},
	{name: "invalid UTF-8", sql: "SELECT '\xff';", refusals: []string{ruleFileContent}},
	{name: "file too large", sql: strings.Repeat("-", MaxFileBytes+1), refusals: []string{ruleFileTooLarge}},
}

func ruleIDs(fs []Finding) []string {
	var out []string
	for _, f := range fs {
		out = append(out, f.Rule)
	}
	return out
}

func TestAnalyzeFile(t *testing.T) {
	for _, tc := range analyzeCases {
		t.Run(tc.name, func(t *testing.T) {
			name := tc.file
			if name == "" {
				name = "001_test.sql"
			}
			rep := AnalyzeFile(name, []byte(tc.sql))
			check := func(list string, got []Finding, want []string) {
				t.Helper()
				if ids := ruleIDs(got); !reflect.DeepEqual(ids, want) {
					t.Errorf("%s: got %v, want %v\n%+v", list, ids, want, got)
				}
			}
			check("refusals", rep.Refusals, tc.refusals)
			check("destructiveChanges", rep.DestructiveChanges, tc.destructive)
			check("hazards", rep.Hazards, tc.hazards)
			check("lint", rep.Lint, tc.lint)
			if rep.Transactional == tc.nonTx {
				t.Errorf("transactional = %v, want %v", rep.Transactional, !tc.nonTx)
			}
			if rep.Refused != (len(tc.refusals) > 0) || rep.Destructive != (len(tc.destructive) > 0) {
				t.Errorf("refused = %v, destructive = %v", rep.Refused, rep.Destructive)
			}
			if rep.Checksum != Checksum([]byte(tc.sql)) {
				t.Errorf("checksum = %s", rep.Checksum)
			}
			for _, f := range append(append(append(rep.Refusals, rep.DestructiveChanges...), rep.Hazards...), rep.Lint...) {
				if f.Message == "" || f.File != "" {
					t.Errorf("finding %+v: want a message and no file", f)
				}
			}
		})
	}
}

func TestAnalyzeFileFindingPosition(t *testing.T) {
	rep := AnalyzeFile("001.sql", []byte("-- header\nSELECT 1;\n\nCREATE INDEX CONCURRENTLY i\n  ON t (a);"))
	if len(rep.Refusals) != 1 {
		t.Fatalf("refusals = %+v", rep.Refusals)
	}
	f := rep.Refusals[0]
	if f.Statement != 2 || f.Line != 4 || !strings.Contains(f.Message, "-- zentoris:txmode none") {
		t.Errorf("finding = %+v; want statement 2, line 4 and a hint naming the directive", f)
	}
	if rep.Statements != 2 {
		t.Errorf("statements = %d", rep.Statements)
	}
}

// TestHeaderAgreesWithLineRule holds the header cases of the line-based reader the
// platform applies files with, plus cases where a reader could disagree: each row either
// gets the same transactional verdict or is refused.
func TestHeaderAgreesWithLineRule(t *testing.T) {
	cases := []struct {
		name    string
		sql     string
		nonTx   bool
		refused bool
	}{
		{"atlas spelling", "-- atlas:txmode none\nCREATE INDEX CONCURRENTLY ix ON t (a);\n", true, false},
		{"zentoris spelling", "-- zentoris:txmode none\nCREATE INDEX CONCURRENTLY ix ON t (a);\n", true, false},
		{"BOM, CRLF and a later comment", "\ufeff-- atlas:txmode none\r\n\r\n-- Create index\r\nCREATE INDEX CONCURRENTLY ix ON t (a);\r\n", true, false},
		{"after other comments, extra spaces", "-- Create index \"ix\" to table: \"t\"\n\n--   atlas:txmode   none  \nCREATE INDEX CONCURRENTLY ix ON t (a);\n", true, false},
		{"no space after the dashes", "--zentoris:txmode none\nSELECT 1;", true, false},
		{"CONCURRENTLY only in a comment", "-- CONCURRENTLY would lock less, but this table is new and empty.\nCREATE INDEX ix ON t (a);\n", false, false},
		{"directive below the first statement", "CREATE TABLE t (a int);\n-- atlas:txmode none\n", false, false},
		{"directive without a value", "-- atlas:txmode\nCREATE TABLE t (a int);\n", false, true},
		{"directive with extra words", "-- atlas:txmode none please\nCREATE TABLE t (a int);\n", false, true},
		{"another tool's prefix", "-- other:txmode none\nCREATE TABLE t (a int);\n", false, false},
		{"empty file", "", false, false},
		{"block comment first", "/* license */\n-- zentoris:txmode none\nSELECT 1;", false, false},
		{"block comment on the directive line", "/* x */ -- zentoris:txmode none\nSELECT 1;", false, false},
		{"vertical tab before the directive", "\v-- zentoris:txmode none\nSELECT 1;", true, false},
		{"no-break space after the dashes", "--\u00a0zentoris:txmode none\nSELECT 1;", false, true},
		{"ideographic space between the words", "-- zentoris:txmode\u3000none\nSELECT 1;", false, true},
		{"two byte order marks", "\ufeff\ufeff-- zentoris:txmode none\nSELECT 1;", true, true},
		{"a line holding only a no-break space", "\u00a0\n-- zentoris:txmode none\nSELECT 1;", true, true},
		{"line separator in the header", "-- zentoris:txmode none\u2028\nSELECT 1;", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep := AnalyzeFile("001.sql", []byte(tc.sql))
			if rep.Refused != tc.refused {
				t.Errorf("refused = %v, want %v: %+v", rep.Refused, tc.refused, rep.Refusals)
			}
			if !tc.refused && rep.Transactional == tc.nonTx {
				t.Errorf("transactional = %v, want %v", rep.Transactional, !tc.nonTx)
			}
		})
	}
}

func TestRefusedNameIsNotEchoed(t *testing.T) {
	name := "001 \u00e9 bad.sql"
	rep := AnalyzeFile(name, []byte("SELECT 1;"))
	if rep.Name != "" || !rep.Refused {
		t.Errorf("report = %+v", rep)
	}
	if _, err := parseMigration(name, []byte("SELECT 1;")); err == nil || strings.Contains(err.Error(), name) {
		t.Errorf("err = %v", err)
	}
}

func TestChecksum(t *testing.T) {
	if got, want := Checksum([]byte("")), "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"; got != want {
		t.Errorf("Checksum(empty) = %s, want %s", got, want)
	}
	if Checksum([]byte("a\n")) == Checksum([]byte("a\r\n")) {
		t.Error("line endings must not be normalized")
	}
}

func TestParseMigration(t *testing.T) {
	m, err := parseMigration("002_x.sql", []byte(noTx+"CREATE INDEX CONCURRENTLY IF NOT EXISTS i ON t (a);\nANALYZE t;"))
	if err != nil {
		t.Fatalf("parseMigration: %v", err)
	}
	if m.Transactional || len(m.Statements) != 2 || !m.Statements[0].RunsAlone || m.Statements[1].RunsAlone {
		t.Errorf("migration = %+v", m)
	}
	if m.Checksum == "" || m.Name != "002_x.sql" {
		t.Errorf("migration = %+v", m)
	}
	_, err = parseMigration("003_x.sql", []byte("CREATE INDEX CONCURRENTLY i ON t (a);"))
	if err == nil || !strings.Contains(err.Error(), "003_x.sql") || !strings.Contains(err.Error(), "txmode none") {
		t.Errorf("err = %v", err)
	}
}

func TestReadDir(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("002_b.sql", "SELECT 2;")
	write("001_a.sql", "SELECT 1;")
	write("atlas.sum", "not a migration")
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join("sub", "003_c.sql"), "SELECT 3;")

	files, err := ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if got := SortedNames(files); !reflect.DeepEqual(got, []string{"001_a.sql", "002_b.sql"}) {
		t.Errorf("names = %v", got)
	}
	if string(files["001_a.sql"]) != "SELECT 1;" {
		t.Errorf("content = %q", files["001_a.sql"])
	}

	if err := os.Symlink(filepath.Join(dir, "001_a.sql"), filepath.Join(dir, "004_link.sql")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := ReadDir(dir); err == nil || !strings.Contains(err.Error(), "004_link.sql") {
		t.Errorf("err = %v, want a refused symlink", err)
	}
	for _, bad := range []struct{ name, content string }{
		{"005_upper.SQL", "SELECT 5;"},
		{".006_hidden.sql", "SELECT 6;"},
		{"007_big.sql", strings.Repeat("-", MaxFileBytes+1)},
	} {
		d := t.TempDir()
		if err := os.WriteFile(filepath.Join(d, bad.name), []byte(bad.content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadDir(d); err == nil {
			t.Errorf("%s: want an error", bad.name)
		}
	}
	if _, err := ReadDir(filepath.Join(dir, "missing")); err == nil {
		t.Error("want an error for a missing directory")
	}
}

func TestAnalyzeFileSessionSettingHint(t *testing.T) {
	rep := AnalyzeFile("001.sql", []byte(noTx+"SELECT set_config('search_path', 'app', false);"))
	if len(rep.Refusals) != 1 {
		t.Fatalf("refusals = %+v", rep.Refusals)
	}
	if m := rep.Refusals[0].Message; !strings.Contains(m, "every statement starts in a fresh session; schema-qualify names instead") {
		t.Errorf("message = %q; want the fresh-session hint", m)
	}
}
