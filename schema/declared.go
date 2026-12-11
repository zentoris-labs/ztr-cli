package schema

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// declaredScope is what a declared statement may touch: objects in the owned namespaces.
type declaredScope map[string]bool

func newDeclaredScope(ns []string) declaredScope {
	s := declaredScope{}
	for _, n := range ns {
		s[n] = true
	}
	return s
}

// namespace reports whether name (as words.name returns it) is an owned namespace.
func (s declaredScope) namespace(name string) bool {
	return name != "" && !strings.Contains(name, "\x00") && s[name]
}

// object reports whether name is an object in an owned namespace; an unqualified name
// resolves to public, the pinned search_path.
func (s declaredScope) object(name string) bool {
	switch parts := strings.Split(name, "\x00"); {
	case name == "":
		return false
	case len(parts) == 1:
		return s["public"]
	case len(parts) == 2:
		return s[parts[0]]
	}
	return false
}

// column reports whether name is a table.column or schema.table.column of an owned table.
func (s declaredScope) column(name string) bool {
	parts := strings.Split(name, "\x00")
	return len(parts) >= 2 && s.object(strings.Join(parts[:len(parts)-1], "\x00"))
}

// declaredObjects are the kinds of object a declared schema may create, alter or
// comment on by a name in an owned namespace.
var declaredObjects = map[string]bool{
	"TABLE": true, "VIEW": true, "INDEX": true, "SEQUENCE": true, "TYPE": true, "DOMAIN": true,
	"FUNCTION": true, "PROCEDURE": true, "ROUTINE": true, "AGGREGATE": true, "STATISTICS": true,
	"COLLATION": true, "CONVERSION": true,
}

// find returns the index of the first top-level keyword sequence kws at or after i, or -1.
func (w words) find(i int, kws ...string) int {
	depth := 0
	for ; i < len(w); i++ {
		switch w[i].kind {
		case tokLParen:
			depth++
		case tokRParen:
			depth--
		case tokWord:
			if depth == 0 && w.seq(i, kws...) {
				return i
			}
		}
	}
	return -1
}

// declaredRefusal says why statement w may not be part of a declared schema, or "". The
// replay runs before any approval, so only object DDL in the owned namespaces is admitted.
func declaredRefusal(w words, s declaredScope) string {
	for _, t := range w {
		if t.kind == tokWord && t.up == "TABLESPACE" {
			return "a tablespace is an object of the server, not of the schema"
		}
	}
	if setsSessionConfig(w) {
		return "set_config changes a setting for the rest of the session"
	}
	if f := destructive(w); len(f) > 0 {
		return f[0].msg
	}
	switch w.up(0) {
	case "CREATE":
		return s.createRefusal(w)
	case "ALTER":
		return s.alterRefusal(w)
	case "COMMENT":
		return s.commentRefusal(w)
	case "GRANT", "REVOKE":
		return s.grantRefusal(w)
	}
	return statementName(w) + " is not object DDL"
}

// statementName names a statement by its first keyword, for a refusal.
func statementName(w words) string {
	if w.up(0) == "" {
		return "the statement"
	}
	return w.up(0)
}

func outside(kind, name string) string {
	return fmt.Sprintf("%s %s is not in an owned namespace", kind, boundObject(strings.ReplaceAll(name, "\x00", ".")))
}

func (s declaredScope) createRefusal(w words) string {
	i := 1
	if w.seq(i, "OR", "REPLACE") {
		i += 2
	}
	for {
		switch w.up(i) {
		case "TEMP", "TEMPORARY":
			return "a temporary object is not part of a schema"
		case "GLOBAL", "LOCAL", "UNLOGGED", "RECURSIVE", "UNIQUE", "CONSTRAINT":
			i++
			continue
		}
		break
	}
	kind := w.up(i)
	switch {
	case kind == "TABLE":
		name, j := w.name(w.skip(i+1, "IF", "NOT", "EXISTS"))
		if !s.object(name) {
			return outside("table", name)
		}
		if w.find(j, "AS") >= 0 {
			return "CREATE TABLE ... AS runs a query; declare the table's columns instead"
		}
		return ""
	case kind == "MATERIALIZED" && w.up(i+1) == "VIEW":
		if name, _ := w.name(w.skip(i+2, "IF", "NOT", "EXISTS")); !s.object(name) {
			return outside("materialized view", name)
		}
		return ""
	case kind == "INDEX":
		j := w.skip(i+1, "CONCURRENTLY", "IF", "NOT", "EXISTS")
		if w.up(j) != "ON" {
			_, j = w.name(j)
		}
		if w.up(j) != "ON" {
			return "CREATE INDEX must name its table with ON"
		}
		if table, _ := w.name(w.skip(j+1, "ONLY")); !s.object(table) {
			return outside("table", table)
		}
		return ""
	case kind == "STATISTICS":
		j := w.skip(i+1, "IF", "NOT", "EXISTS")
		if w.up(j) != "ON" {
			name, _ := w.name(j)
			if !s.object(name) {
				return outside("statistics", name)
			}
		}
		if k := w.find(j, "FROM"); k >= 0 {
			if table, _ := w.name(k + 1); !s.object(table) {
				return outside("table", table)
			}
		}
		return ""
	case kind == "VIEW" || declaredObjects[kind]:
		if name, _ := w.name(w.skip(i+1, "IF", "NOT", "EXISTS")); !s.object(name) {
			return outside(strings.ToLower(kind), name)
		}
		return ""
	case kind == "TEXT" && w.up(i+1) == "SEARCH" && (w.up(i+2) == "CONFIGURATION" || w.up(i+2) == "DICTIONARY"):
		if name, _ := w.name(i + 3); !s.object(name) {
			return outside("text search "+strings.ToLower(w.up(i+2)), name)
		}
		return ""
	case kind == "TRIGGER" || kind == "POLICY":
		return s.onTable(w, i+1, "ON")
	case kind == "RULE":
		return s.onTable(w, i+1, "TO")
	case kind == "SCHEMA":
		j := w.skip(i+1, "IF", "NOT", "EXISTS")
		name, j := w.name(j)
		if !s.namespace(name) {
			return outside("schema", name)
		}
		if w.up(j) == "AUTHORIZATION" {
			_, j = w.name(j + 1)
		}
		if j < len(w) {
			return "CREATE SCHEMA may not create objects itself; declare each as a statement of its own"
		}
		return ""
	case kind == "EXTENSION":
		name, j := w.name(w.skip(i+1, "IF", "NOT", "EXISTS"))
		if !declaredExtensions[name] {
			return "CREATE EXTENSION " + strings.ReplaceAll(name, "\x00", ".") + " is not one a declared schema may create; it may create " + strings.Join(slices.Sorted(maps.Keys(declaredExtensions)), ", ")
		}
		if k := w.find(j, "SCHEMA"); k >= 0 {
			if name, _ := w.name(k + 1); !s.namespace(name) {
				return outside("schema", name)
			}
		} else if !s["public"] {
			return "CREATE EXTENSION must name an owned namespace with SCHEMA"
		}
		return ""
	}
	return "CREATE " + cmp.Or(kind, "...") + " does not create an object of the owned namespaces"
}

// declaredExtensions are the extensions a declared schema may create: those PostgreSQL
// ships marked trusted, but tcn, which sends notifications, and vector, whose types the
// platform's schemas use. Each keeps to the database
// it is created in; one that reaches beyond it (dblink, postgres_fdw, file_fdw, adminpack,
// an untrusted language) could do so from the replay, which runs before any approval.
var declaredExtensions = map[string]bool{
	"btree_gin": true, "btree_gist": true, "citext": true, "cube": true, "dict_int": true,
	"fuzzystrmatch": true, "hstore": true, "intarray": true, "isn": true, "lo": true,
	"ltree": true, "pg_trgm": true, "pgcrypto": true, "plpgsql": true, "seg": true,
	"tablefunc": true, "tsm_system_rows": true, "tsm_system_time": true, "unaccent": true,
	"uuid-ossp": true, "vector": true,
}

// onTable checks the object named at i, then the table named after the top-level
// keyword on: a trigger, policy or rule lives in its table's namespace.
func (s declaredScope) onTable(w words, i int, on string) string {
	_, j := w.name(i)
	k := w.find(j, on)
	if k < 0 {
		return w.up(0) + " must name the table with " + on
	}
	if table, _ := w.name(w.skip(k+1, "ONLY")); !s.object(table) {
		return outside("table", table)
	}
	return ""
}

func (s declaredScope) alterRefusal(w words) string {
	i := 1
	kind := w.up(i)
	switch {
	case kind == "MATERIALIZED" && w.up(i+1) == "VIEW":
		i++
	case kind == "TEXT" && w.up(i+1) == "SEARCH" && (w.up(i+2) == "CONFIGURATION" || w.up(i+2) == "DICTIONARY"):
		i += 2
	case kind == "TRIGGER" || kind == "POLICY" || kind == "RULE":
		return s.onTable(w, i+1, "ON")
	case kind == "SCHEMA":
		name, j := w.name(i + 1)
		if !s.namespace(name) {
			return outside("schema", name)
		}
		if w.seq(j, "RENAME", "TO") {
			if to, _ := w.name(j + 2); !s.namespace(to) {
				return outside("schema", to)
			}
		}
		return ""
	case w.seq(i, "DEFAULT", "PRIVILEGES"):
		k := w.find(i, "IN", "SCHEMA")
		if k < 0 {
			return "ALTER DEFAULT PRIVILEGES must name the owned namespaces with IN SCHEMA"
		}
		return s.names(w, k+2, s.namespace, "schema")
	case kind != "VIEW" && !declaredObjects[kind]:
		return "ALTER " + cmp.Or(kind, "...") + " does not alter an object of the owned namespaces"
	}
	name, j := w.name(w.skip(i+1, "IF", "EXISTS", "ONLY"))
	if !s.object(name) {
		return outside(strings.ToLower(kind), name)
	}
	if k := w.find(j, "SET", "SCHEMA"); k >= 0 {
		if to, _ := w.name(k + 2); !s.namespace(to) {
			return outside("schema", to)
		}
	}
	return ""
}

func (s declaredScope) commentRefusal(w words) string {
	if w.up(1) != "ON" {
		return "COMMENT must name its object with ON"
	}
	i := 2
	kind := w.up(i)
	switch {
	case kind == "COLUMN":
		if name, _ := w.name(i + 1); !s.column(name) {
			return outside("column", name)
		}
		return ""
	case kind == "SCHEMA":
		if name, _ := w.name(i + 1); !s.namespace(name) {
			return outside("schema", name)
		}
		return ""
	case kind == "EXTENSION":
		return ""
	case kind == "CONSTRAINT" || kind == "TRIGGER" || kind == "POLICY" || kind == "RULE":
		_, j := w.name(i + 1)
		if w.up(j) != "ON" {
			return "COMMENT ON " + kind + " must name the table with ON"
		}
		if name, _ := w.name(w.skip(j+1, "DOMAIN")); !s.object(name) {
			return outside("object", name)
		}
		return ""
	case kind == "MATERIALIZED" && w.up(i+1) == "VIEW":
		i++
	case kind == "TEXT" && w.up(i+1) == "SEARCH" && (w.up(i+2) == "CONFIGURATION" || w.up(i+2) == "DICTIONARY"):
		i += 2
	case kind != "VIEW" && !declaredObjects[kind]:
		return "COMMENT ON " + cmp.Or(kind, "...") + " does not comment on an object of the owned namespaces"
	}
	if name, _ := w.name(i + 1); !s.object(name) {
		return outside(strings.ToLower(kind), name)
	}
	return ""
}

func (s declaredScope) grantRefusal(w words) string {
	k := w.find(1, "ON")
	if k < 0 {
		return w.up(0) + " of a role changes the server's roles"
	}
	j := k + 1
	switch w.up(j) {
	case "ALL":
		if w.seq(j+2, "IN", "SCHEMA") {
			return s.names(w, j+4, s.namespace, "schema")
		}
		return w.up(0) + " ON ALL must name the owned namespaces with IN SCHEMA"
	case "SCHEMA":
		return s.names(w, j+1, s.namespace, "schema")
	case "TABLE", "SEQUENCE", "FUNCTION", "PROCEDURE", "ROUTINE", "TYPE", "DOMAIN":
		return s.names(w, j+1, s.object, strings.ToLower(w.up(j)))
	case "DATABASE", "TABLESPACE", "LARGE", "FOREIGN", "LANGUAGE", "PARAMETER":
		return w.up(0) + " ON " + w.up(j) + " does not grant on an object of the owned namespaces"
	}
	return s.names(w, j, s.object, "table")
}

// names checks the comma-separated names (each maybe followed by an argument list)
// starting at i.
func (s declaredScope) names(w words, i int, owned func(string) bool, kind string) string {
	for {
		name, j := w.name(i)
		if !owned(name) {
			return outside(kind, name)
		}
		j = w.skipParens(j)
		if j >= len(w) || w[j].kind != tokComma {
			return ""
		}
		i = j + 1
	}
}

// withNoData returns materialized view statement st ending WITH NO DATA: the replay
// creates the view without running its query, and the hash does not read whether a
// view is populated.
func withNoData(st Statement) string {
	w, off := words(st.tokens), st.tokens[0].start
	switch n := len(w); {
	case n >= 3 && w.up(n-3) == "WITH" && w.up(n-2) == "NO" && w.up(n-1) == "DATA":
		return st.SQL
	case n >= 2 && w.up(n-2) == "WITH" && w.up(n-1) == "DATA":
		return st.SQL[:w[n-1].start-off] + "NO " + st.SQL[w[n-1].start-off:]
	}
	return st.SQL + " WITH NO DATA"
}
