package schema

import (
	"sort"
	"strconv"
	"strings"
)

// This file holds the statement rules. Every rule reads a statement's tokens, never its
// raw text, so a keyword inside a comment, a string or a dollar-quoted body never counts.

// words is a statement's token list with helpers for keyword matching.
type words []token

// up returns the upper-cased keyword at i, or "" when i is out of range or not a word.
func (w words) up(i int) string {
	if i < 0 || i >= len(w) || w[i].kind != tokWord {
		return ""
	}
	return w[i].up
}

// seq reports whether the words starting at i are exactly kws.
func (w words) seq(i int, kws ...string) bool {
	for k, kw := range kws {
		if w.up(i+k) != kw {
			return false
		}
	}
	return true
}

// skip returns the index after any of the optional keywords kws starting at i, in any
// order.
func (w words) skip(i int, kws ...string) int {
	for {
		found := false
		for _, kw := range kws {
			if w.up(i) == kw {
				i++
				found = true
			}
		}
		if !found {
			return i
		}
	}
}

// skipParens returns the index after a parenthesized group starting at i, or i when no
// group starts there.
func (w words) skipParens(i int) int {
	if i >= len(w) || w[i].kind != tokLParen {
		return i
	}
	depth := 0
	for ; i < len(w); i++ {
		switch w[i].kind {
		case tokLParen:
			depth++
		case tokRParen:
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return i
}

// topLevel reports whether the keyword sequence kws appears outside parentheses
// anywhere at or after i.
func (w words) topLevel(i int, kws ...string) bool {
	depth := 0
	for ; i < len(w); i++ {
		switch w[i].kind {
		case tokLParen:
			depth++
		case tokRParen:
			depth--
		case tokWord:
			if depth == 0 && w.seq(i, kws...) {
				return true
			}
		}
	}
	return false
}

// name reads a possibly qualified object name starting at i and returns it normalized
// the way PostgreSQL folds it (unquoted parts lower-cased), its parts joined by a NUL so
// that a qualified name never equals an unqualified one, and the index after it. It
// returns "" when no name starts at i.
func (w words) name(i int) (string, int) {
	var parts []string
	for i < len(w) {
		switch w[i].kind {
		case tokWord:
			parts = append(parts, strings.ToLower(w[i].up))
		case tokIdent:
			parts = append(parts, w[i].value)
		default:
			return strings.Join(parts, "\x00"), i
		}
		i++
		if i >= len(w) || w[i].kind != tokDot {
			break
		}
		i++
	}
	return strings.Join(parts, "\x00"), i
}

// clauses splits the tokens from i on into comma-separated clauses outside parentheses,
// as the actions of an ALTER TABLE are separated.
func (w words) clauses(i int) []words {
	var out []words
	depth, start := 0, i
	for ; i < len(w); i++ {
		switch w[i].kind {
		case tokLParen:
			depth++
		case tokRParen:
			depth--
		case tokComma:
			if depth == 0 {
				out = append(out, w[start:i])
				start = i + 1
			}
		}
	}
	return append(out, w[start:])
}

// nonTransactional names the statement when PostgreSQL always refuses to run it inside
// a transaction block, and returns "" otherwise.
func nonTransactional(toks []token) string {
	w := words(toks)
	switch w.up(0) {
	case "CREATE":
		i := w.skip(1, "UNIQUE")
		switch {
		case w.seq(i, "INDEX", "CONCURRENTLY"):
			return "CREATE INDEX CONCURRENTLY"
		case w.up(1) == "DATABASE":
			return "CREATE DATABASE"
		case w.up(1) == "TABLESPACE":
			return "CREATE TABLESPACE"
		case w.up(1) == "SUBSCRIPTION":
			return "CREATE SUBSCRIPTION"
		}
	case "DROP":
		switch {
		case w.seq(1, "INDEX", "CONCURRENTLY"):
			return "DROP INDEX CONCURRENTLY"
		case w.up(1) == "DATABASE":
			return "DROP DATABASE"
		case w.up(1) == "TABLESPACE":
			return "DROP TABLESPACE"
		case w.up(1) == "SUBSCRIPTION":
			return "DROP SUBSCRIPTION"
		}
	case "DISCARD":
		if w.up(1) == "ALL" {
			return "DISCARD ALL"
		}
	case "REINDEX":
		i := w.skipParens(1)
		switch w.up(i) {
		case "SCHEMA", "DATABASE", "SYSTEM":
			return "REINDEX " + w.up(i)
		}
		if w.up(i+1) == "CONCURRENTLY" || optionOn(w, "CONCURRENTLY") {
			return "REINDEX CONCURRENTLY"
		}
	case "VACUUM":
		return "VACUUM"
	case "CLUSTER":
		// CLUSTER without a table re-clusters the whole database.
		i := w.skipParens(w.skip(1, "VERBOSE"))
		if i >= len(w) {
			return "CLUSTER without a table"
		}
	case "ALTER":
		switch {
		case w.seq(1, "SYSTEM"):
			return "ALTER SYSTEM"
		case w.up(1) == "DATABASE" && w.topLevel(2, "SET", "TABLESPACE"):
			return "ALTER DATABASE ... SET TABLESPACE"
		case w.up(1) == "TABLE" && w.topLevel(2, "DETACH", "PARTITION") && w.topLevel(2, "CONCURRENTLY"):
			return "ALTER TABLE ... DETACH PARTITION ... CONCURRENTLY"
		}
	}
	return ""
}

// concurrentIndex reports a statement that builds, rebuilds or drops an index
// concurrently: CREATE [UNIQUE] INDEX CONCURRENTLY, REINDEX ... CONCURRENTLY (or with the
// CONCURRENTLY option) and DROP INDEX CONCURRENTLY. Each takes only a SHARE UPDATE
// EXCLUSIVE lock on its table, which blocks no reads or writes, and waits for older
// transactions as lock waits. ALTER TABLE ... DETACH PARTITION ... CONCURRENTLY is not one:
// its second step takes an ACCESS EXCLUSIVE lock on the partition.
func concurrentIndex(toks []token) bool {
	w := words(toks)
	switch w.up(0) {
	case "CREATE":
		return w.seq(w.skip(1, "UNIQUE"), "INDEX", "CONCURRENTLY")
	case "DROP":
		return w.seq(1, "INDEX", "CONCURRENTLY")
	case "REINDEX":
		i := w.skipParens(1)
		return w.up(i+1) == "CONCURRENTLY" || optionOn(w, "CONCURRENTLY")
	}
	return false
}

// transactionControl names a statement that starts, ends or marks a transaction, and
// returns "" for any other statement. A migration never controls transactions itself:
// the runner owns them.
func transactionControl(toks []token) string {
	w := words(toks)
	switch w.up(0) {
	case "BEGIN", "COMMIT", "END", "ROLLBACK", "ABORT", "SAVEPOINT", "RELEASE":
		return w.up(0)
	case "START":
		if w.up(1) == "TRANSACTION" {
			return "START TRANSACTION"
		}
	case "PREPARE":
		if w.up(1) == "TRANSACTION" {
			return "PREPARE TRANSACTION"
		}
	}
	return ""
}

// sessionSetting names a statement that changes a setting for the rest of the session
// (SET, SET SESSION, RESET, SET ROLE, SET SESSION AUTHORIZATION, SET SESSION
// CHARACTERISTICS), and returns "" for any other statement. SET LOCAL, SET TRANSACTION
// and SET CONSTRAINTS last only for the current transaction.
func sessionSetting(toks []token) string {
	w := words(toks)
	switch w.up(0) {
	case "RESET":
		return "RESET"
	case "SET":
		switch w.up(1) {
		case "LOCAL", "TRANSACTION", "CONSTRAINTS":
			return ""
		case "ROLE":
			return "SET ROLE"
		case "SESSION":
			switch w.up(2) {
			case "AUTHORIZATION":
				return "SET SESSION AUTHORIZATION"
			case "CHARACTERISTICS":
				return "SET SESSION CHARACTERISTICS"
			}
		}
		return "SET"
	}
	return ""
}

// setsSessionConfig reports whether a statement calls set_config (bare or qualified,
// anywhere in it) with a third argument other than the literal true, which changes the
// setting for the rest of the session instead of the transaction.
func setsSessionConfig(toks []token) bool {
	w := words(toks)
	for i := range w {
		named := (w[i].kind == tokWord && w.up(i) == "SET_CONFIG") ||
			(w[i].kind == tokIdent && w[i].value == "set_config")
		if !named || i+1 >= len(w) || w[i+1].kind != tokLParen {
			continue
		}
		depth, arg, third := 0, 0, []token{}
		for j := i + 1; j < len(w); j++ {
			switch t := w[j]; {
			case t.kind == tokLParen:
				depth++
				if depth == 1 {
					continue
				}
			case t.kind == tokRParen:
				depth--
			case t.kind == tokComma && depth == 1:
				arg++
				continue
			}
			if depth == 0 {
				break
			}
			if arg == 2 {
				third = append(third, w[j])
			}
		}
		if len(third) != 1 || third[0].kind != tokWord || third[0].up != "TRUE" {
			return true
		}
	}
	return false
}

// unsupportedStatement explains why a statement is refused in any file, or returns "".
func unsupportedStatement(toks []token) (rule, msg string) {
	w := words(toks)
	switch {
	case hasBackslash(w):
		return ruleMetaCommand, "a backslash command is a psql client command, not SQL; remove it"
	case w.up(0) == "COPY" && w.topLevel(1, "FROM", "STDIN"):
		return ruleCopyStdin, "COPY ... FROM STDIN reads data that follows inline, which a migration cannot carry; use INSERT statements instead"
	case setsStandardConformingStrings(w):
		return ruleStringsSetting, "changing standard_conforming_strings (or writing to pg_settings) changes how every later string is read; migrations are always read with it on - remove the statement"
	}
	return "", ""
}

// hasBackslash reports whether a backslash appears outside any string, comment or
// quoted identifier: in SQL it is only ever a psql client command.
func hasBackslash(w words) bool {
	for _, t := range w {
		if t.kind == tokOp && t.up == "\\" {
			return true
		}
	}
	return false
}

// isString reports whether a token is a string constant: '...', E'...' or dollar-quoted.
func isString(t token) bool { return t.kind == tokString || t.kind == tokDollar }

// setsStandardConformingStrings reports whether a statement changes the
// standard_conforming_strings setting: SET, SET SESSION, SET LOCAL or RESET of it, an
// ALTER ... SET or RESET of it, set_config('standard_conforming_strings', ...), or any
// UPDATE of pg_settings, which sets parameters the way set_config does.
func setsStandardConformingStrings(w words) bool {
	const setting = "standard_conforming_strings"
	for i := range w {
		if w.up(i) == "UPDATE" {
			j := i + 1
			if w.up(j) == "ONLY" {
				j++
			}
			if n, _ := w.name(j); n == "pg_settings" || n == "pg_catalog\x00pg_settings" {
				return true
			}
		}
		named := (w[i].kind == tokWord && strings.EqualFold(w[i].up, setting)) ||
			(w[i].kind == tokIdent && strings.EqualFold(w[i].value, setting))
		switch {
		case named && (w.up(i-1) == "SET" || w.up(i-1) == "RESET" ||
			w.up(i-1) == "SESSION" || w.up(i-1) == "LOCAL"):
			return true
		case w.up(i) == "SET_CONFIG" && i+2 < len(w) && w[i+1].kind == tokLParen &&
			isString(w[i+2]) && strings.EqualFold(strings.TrimSpace(w[i+2].value), setting):
			return true
		}
	}
	return false
}

// addedEnumLabel returns the label of an ALTER TYPE ... ADD VALUE statement, or nil for
// any other statement.
func addedEnumLabel(toks []token) *string {
	w := words(toks)
	if !w.seq(0, "ALTER", "TYPE") {
		return nil
	}
	for i := 2; i < len(w); i++ {
		if !w.seq(i, "ADD", "VALUE") {
			continue
		}
		j := i + 2
		if w.seq(j, "IF", "NOT", "EXISTS") {
			j += 3
		}
		if j < len(w) && isString(w[j]) {
			label := w[j].value
			return &label
		}
		return nil
	}
	return nil
}

// stringsIn returns the distinct values of the statement's string constants that are
// keys of labels, in ascending order.
func stringsIn(toks []token, labels map[string]int) []string {
	var out []string
	seen := map[string]bool{}
	for _, t := range toks {
		if _, ok := labels[t.value]; ok && isString(t) && !seen[t.value] {
			seen[t.value] = true
			out = append(out, t.value)
		}
	}
	sort.Strings(out)
	return out
}

// createdTable returns the table a CREATE TABLE statement creates, or "". CREATE TABLE
// IF NOT EXISTS returns "": the table may already exist and be in use.
// createsTempTable reports a CREATE [GLOBAL | LOCAL] TEMP | TEMPORARY TABLE.
func createsTempTable(toks []token) bool {
	w := words(toks)
	if w.up(0) != "CREATE" {
		return false
	}
	i := w.skip(1, "GLOBAL", "LOCAL")
	return (w.up(i) == "TEMP" || w.up(i) == "TEMPORARY") && w.up(w.skip(i+1, "UNLOGGED")) == "TABLE"
}

func createdTable(toks []token) string {
	w := words(toks)
	if w.up(0) != "CREATE" {
		return ""
	}
	i := w.skip(1, "GLOBAL", "LOCAL", "TEMP", "TEMPORARY", "UNLOGGED")
	if w.up(i) != "TABLE" {
		return ""
	}
	if w.seq(i+1, "IF", "NOT", "EXISTS") {
		return ""
	}
	name, _ := w.name(i + 1)
	return name
}

// alterTable returns the table and the actions of an ALTER TABLE statement, or ok false.
func alterTable(toks []token) (table string, actions []words, ok bool) {
	w := words(toks)
	if !w.seq(0, "ALTER", "TABLE") {
		return "", nil, false
	}
	i := 2
	if w.seq(i, "IF", "EXISTS") {
		i += 2
	}
	i = w.skip(i, "ONLY")
	table, i = w.name(i)
	if i < len(w) && w[i].kind == tokOp && w[i].up == "*" {
		i++ // the "*" of "name *"
	}
	return table, w.clauses(i), table != ""
}

// indexTable returns the table of a CREATE INDEX statement, or "".
func indexTable(w words) string {
	depth := 0
	for i := range w {
		switch w[i].kind {
		case tokLParen:
			depth++
		case tokRParen:
			depth--
		case tokWord:
			if depth == 0 && w[i].up == "ON" {
				name, _ := w.name(w.skip(i+1, "ONLY"))
				return name
			}
		}
	}
	return ""
}

// finding is a rule hit inside a file, before it is placed in a report.
type finding struct {
	rule string
	msg  string
}

// destructive returns the destructive changes a statement makes. It is conservative:
// a statement that may delete or rewrite data it cannot see counts (a DO block's body, a
// DROP ... CASCADE, which also drops whatever depends on the object - a column of a
// dropped type or domain with its data, for example).
func destructive(toks []token) []finding {
	w := words(toks)
	var out []finding
	add := func(rule, msg string) { out = append(out, finding{rule, msg}) }
	switch {
	case w.seq(0, "DROP", "TABLE"):
		add(ruleDropTable, "DROP TABLE deletes a table and its data")
	case w.seq(0, "DROP", "SCHEMA"):
		add(ruleDropSchema, "DROP SCHEMA deletes a schema and everything in it")
	case w.seq(0, "DROP", "MATERIALIZED", "VIEW"):
		add(ruleDropMatView, "DROP MATERIALIZED VIEW deletes a materialized view and the data it holds")
	case w.seq(0, "DROP", "SEQUENCE"):
		add(ruleDropSequence, "DROP SEQUENCE deletes a sequence and its current value")
	case w.seq(0, "DROP", "EXTENSION"):
		add(ruleDropExtension, "DROP EXTENSION deletes the extension's objects, its own tables with their data included, and with CASCADE every object that uses it")
	case w.seq(0, "DROP", "DATABASE"):
		add(ruleDropDatabase, "DROP DATABASE deletes a database and everything in it")
	case w.seq(0, "DROP", "OWNED"):
		add(ruleDropOwned, "DROP OWNED deletes every object the roles own, with its data")
	case w.up(0) == "DROP" && w.topLevel(1, "CASCADE"):
		add(ruleDropCascade, "DROP ... CASCADE also deletes every object that depends on this one, for example each column of a dropped type or domain with its data")
	case w.up(0) == "TRUNCATE":
		add(ruleTruncate, "TRUNCATE deletes every row of a table")
	case w.up(0) == "DO":
		add(ruleDoBlock, "the body of a DO block is not checked, so it counts as destructive: it may delete or rewrite data")
	}
	if alterTypeAttribute(w) {
		add(ruleTypeAttribute, "ALTER TYPE ... DROP ATTRIBUTE or ALTER ATTRIBUTE ... TYPE deletes or converts a composite type's attribute, in every table of that type with CASCADE")
	}
	const dropConstraintCascade = "DROP CONSTRAINT ... CASCADE also deletes every object that depends on the constraint, for example a view that groups by the primary key"
	if _, actions, ok := alterTable(toks); ok {
		for _, a := range actions {
			if a.up(0) == "DROP" && a.up(1) != "CONSTRAINT" {
				out = append(out, finding{ruleDropColumn, "ALTER TABLE ... DROP COLUMN deletes a column and its data"})
			}
			if a.seq(0, "DROP", "CONSTRAINT") && a.topLevel(2, "CASCADE") {
				out = append(out, finding{ruleDropCascade, dropConstraintCascade})
			}
			if alterColumnType(a) {
				out = append(out, finding{ruleColumnType,
					"ALTER COLUMN ... TYPE may narrow the column or convert its values; the previous type is not visible to the check, so every type change counts as destructive"})
			}
		}
	}
	if w.seq(0, "ALTER", "DOMAIN") && w.topLevel(2, "DROP", "CONSTRAINT") && w.topLevel(2, "CASCADE") {
		add(ruleDropCascade, dropConstraintCascade)
	}
	if mergeChanges(w) {
		add(ruleMergeChange, "MERGE with an UPDATE or DELETE action, or with WHEN NOT MATCHED BY SOURCE, rewrites or deletes rows of its target whatever its join condition, so it counts as destructive")
	}
	if unqualifiedDelete(w) {
		add(ruleDeleteAll, "DELETE without a WHERE clause deletes every row of a table")
	}
	if unqualifiedUpdate(w) {
		add(ruleUpdateAll, "UPDATE without a WHERE clause rewrites every row of a table")
	}
	return out
}

// alterTypeAttribute reports an ALTER TYPE with a DROP ATTRIBUTE or ALTER ATTRIBUTE ...
// [SET DATA] TYPE action.
func alterTypeAttribute(w words) bool {
	if !w.seq(0, "ALTER", "TYPE") {
		return false
	}
	_, i := w.name(2)
	for _, a := range w.clauses(i) {
		switch {
		case a.seq(0, "DROP", "ATTRIBUTE"):
			return true
		case a.seq(0, "ALTER", "ATTRIBUTE"):
			_, j := a.name(a.skip(2))
			if a.seq(j, "SET", "DATA") {
				j += 2
			}
			if a.up(j) == "TYPE" {
				return true
			}
		}
	}
	return false
}

// definesCode reports a CREATE of an object whose body only defines statements to run
// later (a rule, trigger, function, procedure or policy), never runs them.
func definesCode(w words) bool {
	if w.up(0) != "CREATE" {
		return false
	}
	switch w.up(w.skip(1, "OR", "REPLACE", "CONSTRAINT", "EVENT")) {
	case "RULE", "TRIGGER", "FUNCTION", "PROCEDURE", "POLICY":
		return true
	}
	return false
}

// body returns the index where the statement's own command starts: after EXPLAIN and its
// options (with or without ANALYZE), after PREPARE name [(types)] AS, and after the AS of
// any other CREATE (the query of CREATE TABLE ... AS or CREATE MATERIALIZED VIEW). It
// returns -1 for a CREATE that defines code (definesCode) or has no query.
func body(w words) int {
	if definesCode(w) {
		return -1
	}
	i := 0
	for i < len(w) {
		switch w.up(i) {
		case "EXPLAIN":
			i++
			if i < len(w) && w[i].kind == tokLParen {
				i = w.skipParens(i)
			} else {
				i = w.skip(i, "ANALYZE", "ANALYSE", "VERBOSE")
			}
			continue
		case "PREPARE":
			_, j := w.name(i + 1)
			if j = w.skipParens(j); w.up(j) == "AS" {
				i = j + 1
				continue
			}
		case "CREATE":
			for j, depth := i+1, 0; j < len(w); j++ {
				switch {
				case w[j].kind == tokLParen:
					depth++
				case w[j].kind == tokRParen:
					depth--
				case depth == 0 && w.up(j) == "AS":
					return j + 1
				}
			}
			return -1
		}
		return i
	}
	return i
}

// unqualifiedUpdate reports whether an UPDATE command in the statement has no WHERE
// clause at its own depth: the statement's own UPDATE (also after EXPLAIN or PREPARE ...
// AS), one in a parenthesized query (a WITH query, COPY (...)), or one at the top level
// of a query that starts with WITH, the statement or a parenthesized one - after its
// queries and any SEARCH or CYCLE clause. An UPDATE
// keyword anywhere else is not a command (FOR [NO KEY] UPDATE, DO UPDATE, ON UPDATE, OR
// UPDATE, GRANT ... UPDATE, THEN UPDATE of a MERGE, which mergeChanges counts), and a
// CREATE of a rule, trigger, function, procedure or policy defines an UPDATE without
// running it.
func unqualifiedUpdate(w words) bool {
	b := body(w)
	if b < 0 {
		return false
	}
	// withLevel[i]: token i sits at the top level of a query that starts with WITH - the
	// statement's body, or a parenthesized query such as COPY (WITH ... UPDATE ...).
	withLevel := make([]bool, len(w))
	stack := []bool{false}
	for i := range w {
		switch {
		case i == b:
			stack[len(stack)-1] = w.up(b) == "WITH"
		case w[i].kind == tokRParen && len(stack) > 1:
			stack = stack[:len(stack)-1]
		}
		withLevel[i] = stack[len(stack)-1]
		if w[i].kind == tokLParen {
			stack = append(stack, w.up(i+1) == "WITH")
		}
	}
	command := func(i int) bool {
		if w.up(i) != "UPDATE" || i < b {
			return false
		}
		if i == b || w[i-1].kind == tokLParen {
			return true
		}
		switch w.up(i - 1) {
		case "FOR", "KEY", "DO", "THEN", "OR", "ON", "OF":
			return false
		}
		return withLevel[i]
	}
	return unqualified(w, command)
}

// mergeChanges reports a MERGE (also after EXPLAIN, PREPARE ... AS or a WITH, or inside a
// WITH query) that may change existing rows: it has a DELETE or THEN UPDATE action, or a
// WHEN NOT MATCHED BY SOURCE clause. A MERGE that only inserts does not count. A CREATE of
// a function or procedure defines a MERGE without running it.
func mergeChanges(w words) bool {
	if definesCode(w) {
		return false
	}
	merge, changes := false, false
	for i := range w {
		switch {
		case w.seq(i, "MERGE", "INTO"):
			merge = true
		case w.up(i) == "DELETE", w.seq(i, "THEN", "UPDATE"), w.seq(i, "BY", "SOURCE"):
			changes = true
		}
	}
	return merge && changes
}

// alterColumnType reports whether an ALTER TABLE action changes a column's type:
// ALTER [COLUMN] name [SET DATA] TYPE.
func alterColumnType(a words) bool {
	if a.up(0) != "ALTER" {
		return false
	}
	i := a.skip(1, "COLUMN")
	_, i = a.name(i)
	if a.seq(i, "SET", "DATA") {
		i += 2
	}
	return a.up(i) == "TYPE"
}

// unqualifiedDelete reports whether any DELETE in the statement, at any nesting depth,
// has no WHERE clause at its own depth.
func unqualifiedDelete(w words) bool {
	return unqualified(w, func(i int) bool { return w.up(i) == "DELETE" && w.up(i+1) == "FROM" })
}

// unqualified reports whether a command that starts where starts reports true has no
// WHERE clause at its own depth. One pass: a command opens a pending mark at its depth,
// a WHERE at that depth clears it, and a mark still open when its depth closes (or the
// statement ends) is an unqualified command.
func unqualified(w words, starts func(i int) bool) bool {
	pending := []bool{false} // pending[d]: a command at depth d has not met its WHERE
	for i := range w {
		d := len(pending) - 1
		switch {
		case w[i].kind == tokLParen:
			pending = append(pending, false)
		case w[i].kind == tokRParen:
			if d == 0 {
				continue
			}
			if pending[d] {
				return true
			}
			pending = pending[:d]
		case starts(i):
			pending[d] = true
		case w.up(i) == "WHERE":
			pending[d] = false
		}
	}
	for _, p := range pending {
		if p {
			return true
		}
	}
	return false
}

// hazards returns the lock hazards of a statement. created holds the tables created
// earlier in the same file: statements on a table nobody else can see yet hold no
// lock that matters.
func hazards(toks []token, created map[string]bool) []finding {
	w := words(toks)
	var out []finding
	add := func(rule, msg string) { out = append(out, finding{rule, msg}) }
	switch w.up(0) {
	case "CREATE":
		i := w.skip(1, "UNIQUE")
		if w.up(i) == "INDEX" && w.up(i+1) != "CONCURRENTLY" && !created[indexTable(w)] {
			add(ruleIndexLocks, "CREATE INDEX without CONCURRENTLY blocks writes to the table while the index builds")
		}
	case "DROP":
		if w.up(1) == "INDEX" && w.up(2) != "CONCURRENTLY" {
			add(ruleDropIndexLocks, "DROP INDEX without CONCURRENTLY takes an exclusive lock on the table")
		}
	case "REINDEX":
		if !w.topLevel(1, "CONCURRENTLY") && !optionOn(w, "CONCURRENTLY") {
			add(ruleReindexLocks, "REINDEX without CONCURRENTLY blocks writes while it rebuilds")
		}
	case "VACUUM":
		if w.topLevel(1, "FULL") || optionMayBeOn(w, "FULL") {
			add(ruleTableRewrite, "VACUUM FULL rewrites the table under an exclusive lock")
		}
	case "CLUSTER":
		add(ruleTableRewrite, "CLUSTER rewrites the table under an exclusive lock")
	case "REFRESH":
		if w.seq(1, "MATERIALIZED", "VIEW") && w.up(3) != "CONCURRENTLY" {
			add(ruleRefreshLocks, "REFRESH MATERIALIZED VIEW without CONCURRENTLY blocks reads of the view")
		}
	case "LOCK":
		add(ruleExplicitLock, "LOCK holds a table lock until the transaction ends")
	}
	table, actions, ok := alterTable(toks)
	if !ok || created[table] {
		return out
	}
	for _, a := range actions {
		switch {
		case a.up(0) == "ADD" && isConstraintStart(a, 1):
			c := a.skip(1, "CONSTRAINT")
			if a.up(1) == "CONSTRAINT" {
				_, c = a.name(c)
			}
			switch a.up(c) {
			case "FOREIGN", "CHECK":
				if !a.topLevel(c, "NOT", "VALID") {
					add(ruleConstraintValidates, "adding a FOREIGN KEY or CHECK constraint without NOT VALID scans the table under lock; add it NOT VALID, then VALIDATE CONSTRAINT")
				}
			case "PRIMARY", "UNIQUE", "EXCLUDE":
				if !a.topLevel(c, "USING", "INDEX") {
					add(ruleConstraintIndex, "adding a PRIMARY KEY, UNIQUE or EXCLUDE constraint builds an index under lock; build it CONCURRENTLY first and add the constraint USING INDEX")
				}
			}
		case a.up(0) == "ADD":
			if a.topLevel(1, "PRIMARY", "KEY") || a.topLevel(1, "UNIQUE") {
				add(ruleConstraintIndex, "adding a column with PRIMARY KEY or UNIQUE builds an index under lock")
			}
			if a.topLevel(1, "GENERATED") && a.topLevel(1, "STORED") {
				add(ruleTableRewrite, "adding a STORED generated column rewrites the table under an exclusive lock")
			}
		case alterColumnType(a):
			add(ruleTypeRewrite, "ALTER COLUMN ... TYPE usually rewrites the table under an exclusive lock")
		case a.up(0) == "ALTER" && a.topLevel(1, "SET", "NOT", "NULL"):
			add(ruleSetNotNull, "SET NOT NULL scans the whole table under an exclusive lock")
		}
	}
	return out
}

// optionState is the value a parenthesized option list gives one boolean option.
type optionState int

const (
	optAbsent  optionState = iota // the list does not name the option
	optOn                         // the bare option, or true, on or 1
	optOff                        // false, off or 0
	optInvalid                    // any other value: the server rejects the statement
)

// option reads a boolean option from the parenthesized option list right after a
// statement's first keyword (VACUUM (FULL), REINDEX (CONCURRENTLY)) the way PostgreSQL
// does: the bare option, TRUE, ON and the integer 1 are on; FALSE, OFF and the integer 0
// are off; a 'string' or a "quoted name" holding true, on, false or off (in any case)
// counts as that word; the last occurrence wins. Any other value, yes and no included, is
// optInvalid: the server refuses the statement with "requires a Boolean value", so it
// never runs. Each caller decides that case conservatively for its own question.
func option(w words, name string) optionState {
	if len(w) < 2 || w[1].kind != tokLParen {
		return optAbsent
	}
	list := w[2:w.skipParens(1)]
	if n := len(list); n > 0 && list[n-1].kind == tokRParen {
		list = list[:n-1] // a list left open runs to the statement's end
	}
	state := optAbsent
	for _, c := range list.clauses(0) {
		if c.up(0) != name {
			continue
		}
		state = optInvalid
		switch v := c[1:]; {
		case len(v) == 0:
			state = optOn
		case len(v) == 1:
			state = boolValue(v[0])
		}
	}
	return state
}

// boolValue reads one option value token as PostgreSQL's defGetBoolean does.
func boolValue(t token) optionState {
	var text string
	switch t.kind {
	case tokWord:
		text = t.up
	case tokString, tokIdent, tokDollar:
		text = strings.ToUpper(t.value)
	case tokNumber:
		n, err := strconv.ParseInt(t.up, 0, 64)
		switch {
		case err != nil:
			return optInvalid
		case n == 0:
			return optOff
		case n == 1:
			return optOn
		}
		return optInvalid
	}
	switch text {
	case "TRUE", "ON":
		return optOn
	case "FALSE", "OFF":
		return optOff
	}
	return optInvalid
}

// optionOn reports whether the option list turns the option on. A value the server
// rejects does not: the statement never runs, so it never runs concurrently, for example.
func optionOn(w words, name string) bool { return option(w, name) == optOn }

// optionMayBeOn reports whether the option list may turn the option on: on, or a value
// the server rejects, so a hazard warning still names a statement whose value is wrong.
func optionMayBeOn(w words, name string) bool {
	st := option(w, name)
	return st == optOn || st == optInvalid
}

// isConstraintStart reports whether an ADD action at index i adds a table constraint
// rather than a column.
func isConstraintStart(a words, i int) bool {
	switch a.up(i) {
	case "CONSTRAINT", "PRIMARY", "UNIQUE", "FOREIGN", "CHECK", "EXCLUDE":
		return true
	}
	return false
}

// notRerunnable explains why a statement fails or does something twice when it runs
// again after a partial failure, and returns "" for a statement that is safe to repeat.
func notRerunnable(toks []token) string {
	w := words(toks)
	switch w.up(0) {
	case "CREATE":
		if w.seq(w.skip(1, "UNIQUE"), "INDEX", "CONCURRENTLY") {
			return "a failed CREATE INDEX CONCURRENTLY leaves an INVALID index behind, which IF NOT EXISTS then skips; drop it first with DROP INDEX CONCURRENTLY IF EXISTS"
		}
		if w.seq(1, "OR", "REPLACE") || w.topLevel(1, "IF", "NOT", "EXISTS") {
			return ""
		}
		return "CREATE without IF NOT EXISTS fails when the object already exists"
	case "DROP":
		if w.topLevel(1, "IF", "EXISTS") {
			return ""
		}
		return "DROP without IF EXISTS fails when the object is already gone"
	case "INSERT":
		if w.topLevel(1, "ON", "CONFLICT") {
			return ""
		}
		return "INSERT without ON CONFLICT adds the rows again or fails on a unique key"
	case "ALTER":
		if w.topLevel(1, "RENAME") {
			return "RENAME fails when it already happened"
		}
		if label := addedEnumLabel(toks); label != nil && !w.topLevel(1, "IF", "NOT", "EXISTS") {
			return "ADD VALUE without IF NOT EXISTS fails when the label already exists"
		}
		_, actions, ok := alterTable(toks)
		if !ok {
			return ""
		}
		for _, a := range actions {
			switch {
			case a.up(0) == "ADD" && isConstraintStart(a, 1):
				return "ADD CONSTRAINT fails when the constraint already exists"
			case a.up(0) == "ADD" && !a.seq(a.skip(1, "COLUMN"), "IF", "NOT", "EXISTS"):
				return "ADD COLUMN without IF NOT EXISTS fails when the column already exists"
			case a.up(0) == "DROP" && !a.seq(a.skip(1, "COLUMN", "CONSTRAINT"), "IF", "EXISTS"):
				return "DROP without IF EXISTS fails when the column or constraint is already gone"
			}
		}
	}
	return ""
}
