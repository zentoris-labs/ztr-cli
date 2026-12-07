package schema

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// baselineDDL creates the table holding the schema a declarative run last left. Its one
// row holds the version last recorded (empty for the empty database a create script
// started from), its canonical catalog hash and the rows the hash was computed from;
// and, while a step that runs statement by statement is partly applied, the ledger row
// of that step, the statements done and the schema they left (step_digest,
// step_catalog), with mismatch set once all its statements ran without producing the
// version's hash.
const baselineDDL = `CREATE TABLE IF NOT EXISTS zentoris.schema_catalog (
	version text NOT NULL,
	algorithm integer NOT NULL,
	server_major integer NOT NULL,
	digest text NOT NULL,
	catalog text NOT NULL,
	step text,
	statements_done integer NOT NULL DEFAULT 0,
	step_digest text,
	step_catalog text,
	mismatch boolean NOT NULL DEFAULT false,
	run_id text NOT NULL,
	recorded_at timestamptz NOT NULL
)`

// maxStoredCatalogBytes bounds a catalog the runner reads back from the ledger, or takes
// as input; a larger one is not read.
const maxStoredCatalogBytes = 64 << 20

// baselineRecord is the recorded schema.
type baselineRecord struct {
	// version is the version recorded, "" for the empty database.
	version string
	hash    CatalogHash
	cat     *catalog
	// step is the partly applied step, or nil.
	step *stepProgress
}

// stepProgress is the schema a partly applied step left.
type stepProgress struct {
	name     string
	done     int
	hash     CatalogHash
	cat      *catalog
	mismatch bool
}

// baselineName names the recorded schema in a message.
func baselineName(version string) string {
	if version == "" {
		return "the empty database"
	}
	return "version " + version
}

// stored renders a catalog's rows as StoredCatalog.
func (c *catalog) stored() StoredCatalog {
	out := StoredCatalog{}
	for name, rows := range c.rows {
		enc := make([][]*string, len(rows))
		for i, row := range rows {
			enc[i] = make([]*string, len(row))
			for j, f := range row {
				if f.Valid {
					s := f.String
					enc[i][j] = &s
				}
			}
		}
		out[name] = enc
	}
	return out
}

// encodeCatalog renders a catalog's rows for the ledger.
func encodeCatalog(c *catalog) string {
	b, _ := json.Marshal(c.stored())
	return string(b)
}

// knownCategories are the categories the hash reads.
var knownCategories = func() map[string]bool {
	m := map[string]bool{}
	for _, cq := range catalogQueries {
		m[cq.category] = true
	}
	return m
}()

// catalogFrom turns stored rows back into a catalog of the server major. A category the
// hash does not read is dropped, so its rows change the hash and never reach a result.
func catalogFrom(major int, in StoredCatalog) *catalog {
	c := &catalog{major: major, rows: map[string][]catalogRow{}}
	for name, rows := range in {
		if !knownCategories[name] {
			continue
		}
		for _, row := range rows {
			r := make(catalogRow, len(row))
			for j, f := range row {
				if f != nil {
					r[j] = sql.NullString{String: *f, Valid: true}
				}
			}
			c.rows[name] = append(c.rows[name], r)
		}
	}
	return c
}

// storedSize is the number of bytes of a stored catalog's fields.
func storedSize(in StoredCatalog) int {
	n := 0
	for name, rows := range in {
		n += len(name)
		for _, row := range rows {
			for _, f := range row {
				if f != nil {
					n += len(*f)
				}
				n++
			}
		}
	}
	return n
}

// decodeCatalog reads a catalog back from the ledger and checks it against its hash;
// ok is false when it does not parse or hash to it.
func decodeCatalog(hash CatalogHash, s string) (*catalog, bool) {
	var in StoredCatalog
	if s == "" || hash.Algorithm != CatalogHashAlgorithm || json.Unmarshal([]byte(s), &in) != nil {
		return nil, false
	}
	c := catalogFrom(hash.ServerMajor, in)
	return c, c.hash() == hash
}

// readBaseline reads the recorded schema. exists is false when the table is missing;
// the record is nil when it holds no row, or a row the runner cannot trust: one whose
// rows do not hash to its digest or exceed maxStoredCatalogBytes. A partly applied step
// whose rows cannot be trusted is left out of the record.
func (r *runner) readBaseline(ctx context.Context) (rec *baselineRecord, exists bool, err error) {
	rows, err := r.query(ctx, `SELECT pg_catalog.to_regclass('zentoris.schema_catalog') IS NOT NULL`)
	if err != nil || rows[0][0] != "t" {
		return nil, false, err
	}
	rows, err = r.query(ctx, `SELECT version, algorithm::pg_catalog.text, server_major::pg_catalog.text, digest,
	CASE WHEN pg_catalog.octet_length(catalog) OPERATOR(pg_catalog.<=) $1::pg_catalog.int4 THEN catalog END,
	coalesce(step, ''), statements_done::pg_catalog.text, coalesce(step_digest, ''),
	CASE WHEN pg_catalog.octet_length(step_catalog) OPERATOR(pg_catalog.<=) $1::pg_catalog.int4 THEN step_catalog END,
	mismatch::pg_catalog.text
FROM zentoris.schema_catalog ORDER BY recorded_at DESC LIMIT 1`, fmt.Sprint(maxStoredCatalogBytes))
	if err != nil || len(rows) == 0 {
		return nil, true, err
	}
	row := rows[0]
	algorithm, err1 := strconv.Atoi(row[1])
	major, err2 := strconv.Atoi(row[2])
	hash := CatalogHash{Algorithm: algorithm, ServerMajor: major, Digest: row[3]}
	cat, ok := decodeCatalog(hash, row[4])
	if err1 != nil || err2 != nil || !ok || (row[0] != "" && !refPattern.MatchString(row[0])) {
		r.logf("the schema the ledger recorded does not match its own hash; it is ignored")
		return nil, true, nil
	}
	rec = &baselineRecord{version: row[0], hash: hash, cat: cat}
	if row[5] == "" {
		return rec, true, nil
	}
	done, err := strconv.Atoi(row[6])
	stepHash := CatalogHash{Algorithm: algorithm, ServerMajor: major, Digest: row[7]}
	stepCat, ok := decodeCatalog(stepHash, row[8])
	if err != nil || !ok {
		r.logf("the schema the ledger recorded for a partly applied step does not match its own hash; it is ignored")
		return rec, true, nil
	}
	rec.step = &stepProgress{name: row[5], done: done, hash: stepHash, cat: stepCat, mismatch: row[9] == "t"}
	return rec, true, nil
}

// writeBaseline replaces the recorded schema, in the current transaction, with version
// ref and no partly applied step.
func (r *runner) writeBaseline(ctx context.Context, ref string, cat *catalog) error {
	h := cat.hash()
	if err := r.harden(ctx); err != nil {
		return err
	}
	if err := r.exec(ctx, `DELETE FROM zentoris.schema_catalog`); err != nil {
		return err
	}
	return r.exec(ctx, `INSERT INTO zentoris.schema_catalog (version, algorithm, server_major, digest, catalog, run_id, recorded_at)
VALUES ($1, $2::pg_catalog.int4, $3::pg_catalog.int4, $4, $5, $6, pg_catalog.now())`,
		ref, fmt.Sprint(h.Algorithm), fmt.Sprint(h.ServerMajor), h.Digest, encodeCatalog(cat), r.in.RunID)
}

// writeProgress records, in the current transaction, the schema the partly applied step
// (its ledger row name) left after done statements.
func (r *runner) writeProgress(ctx context.Context, name string, done int, cat *catalog, mismatch bool) error {
	if err := r.harden(ctx); err != nil {
		return err
	}
	rows, err := r.query(ctx, `UPDATE zentoris.schema_catalog SET step = $1, statements_done = $2::pg_catalog.int4,
	step_digest = $3, step_catalog = $4, mismatch = $5::pg_catalog.bool, run_id = $6 RETURNING 1`,
		name, fmt.Sprint(done), cat.hash().Digest, encodeCatalog(cat), fmt.Sprint(mismatch), r.in.RunID)
	if err != nil {
		return err
	}
	if len(rows) != 1 {
		return runnerErrorf("the schema the ledger recorded was removed during the run; a migration must not change zentoris.schema_catalog")
	}
	return nil
}

// DriftResult is the difference between a database's schema and a schema the run knows
// - the one the ledger last recorded, the one a partly applied step left, or the
// target's - over the rows the canonical catalog hash reads. It names objects and what
// kind of row changed, never a definition or a comment's text.
type DriftResult struct {
	// Baseline is the version the schema is compared with: the version the ledger
	// recorded, or the target's when a first adoption is refused; empty for the empty
	// database a create script started from.
	Baseline string `json:"baseline,omitempty"`
	// Step, when set, is the partly applied step whose schema the database is compared
	// with: the schema it left after StatementsDone of its statements, from Baseline.
	Step string `json:"step,omitempty"`
	// StatementsDone is how many statements of Step had run.
	StatementsDone int `json:"statementsDone,omitempty"`
	// Changes are the differing objects, by category, then object.
	Changes []DriftChange `json:"changes"`
	// Omitted counts the changes left out to bound the result.
	Omitted int `json:"omitted"`
}

// DriftChange is one object whose rows differ.
type DriftChange struct {
	// Change is "added" (only the database has it), "removed" (only the compared schema
	// has it) or "changed".
	Change string `json:"change"`
	// Category is the kind of catalog row, as the hash names it: table, column,
	// constraint, index, acl, comment, default-acl, ...
	Category string `json:"category"`
	// Object identifies the object, for example "public.orders" or "public.orders id",
	// at most maxDriftObjectBytes bytes; a longer one is cut and ends in "...".
	Object string `json:"object"`
}

// Bounds of a DriftResult, whatever the compared rows hold: the number of changes, the
// bytes of one object's name and the bytes of all changes together. Changes past a bound
// are counted in Omitted.
const (
	maxDriftChanges     = 200
	maxDriftObjectBytes = 256
	maxDriftBytes       = 32 << 10
)

// driftKeyFields is how many leading fields of a category's rows identify its object;
// one for every category not listed.
var driftKeyFields = map[string]int{
	"column": 2, "constraint": 2, "rule": 2, "trigger": 2, "policy": 2, "domain-constraint": 2,
	"acl": 2, "column-acl": 2, "comment": 2, "other-object": 2, "publication-table": 2,
	"publication-namespace": 2, "default-acl": 3, "extension-member": 3, "extension-member-acl": 3,
}

// driftResult compares the live catalog with the one named baseline, bounded.
func driftResult(baseline string, from, live *catalog) *DriftResult {
	res := &DriftResult{Baseline: baseline, Changes: []DriftChange{}}
	size := 0
	for _, c := range driftChanges(from, live) {
		c.Object = boundObject(c.Object)
		n := len(c.Change) + len(c.Category) + len(c.Object)
		if len(res.Changes) == maxDriftChanges || size+n > maxDriftBytes {
			res.Omitted++
			continue
		}
		size += n
		res.Changes = append(res.Changes, c)
	}
	return res
}

// boundObject makes an object's name printable UTF-8 of at most maxDriftObjectBytes.
func boundObject(s string) string {
	s = strings.Map(func(c rune) rune {
		if unicode.IsPrint(c) || c == ' ' {
			return c
		}
		return '?'
	}, strings.ToValidUTF8(s, "?"))
	if len(s) <= maxDriftObjectBytes {
		return s
	}
	cut := maxDriftObjectBytes - len("...")
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

// driftChanges lists the objects whose rows differ between two catalogs, sorted. Only
// the categories the hash reads are compared.
func driftChanges(from, to *catalog) []DriftChange {
	type side struct{ from, to []string }
	byKey := map[[2]string]*side{}
	add := func(c *catalog, isFrom bool) {
		for name, rows := range c.rows {
			if !knownCategories[name] {
				continue
			}
			n := driftKeyFields[name]
			if n == 0 {
				n = 1
			}
			for _, row := range rows {
				var key []string
				for i := 0; i < n && i < len(row); i++ {
					if row[i].Valid {
						key = append(key, row[i].String)
					}
				}
				k := [2]string{name, strings.Join(key, " ")}
				s := byKey[k]
				if s == nil {
					s = &side{}
					byKey[k] = s
				}
				if isFrom {
					s.from = append(s.from, encodeRow(row))
				} else {
					s.to = append(s.to, encodeRow(row))
				}
			}
		}
	}
	add(from, true)
	add(to, false)
	var out []DriftChange
	for k, s := range byKey {
		slices.Sort(s.from)
		slices.Sort(s.to)
		change := ""
		switch {
		case len(s.from) == 0:
			change = "added"
		case len(s.to) == 0:
			change = "removed"
		case !slices.Equal(s.from, s.to):
			change = "changed"
		default:
			continue
		}
		out = append(out, DriftChange{Change: change, Category: k[0], Object: k[1]})
	}
	slices.SortFunc(out, func(a, b DriftChange) int {
		return strings.Compare(a.Category+"\x00"+a.Object, b.Category+"\x00"+b.Object)
	})
	return out
}

// defaultPrivilegeObjects names the object kinds of pg_default_acl.defaclobjtype as
// ALTER DEFAULT PRIVILEGES writes them.
var defaultPrivilegeObjects = map[string]string{"r": "TABLES", "S": "SEQUENCES", "f": "FUNCTIONS", "T": "TYPES", "n": "SCHEMAS"}

// globalDefaultPrivileges returns one refusal per statement that removes a global
// default privilege of the role the session started as: the ALTER DEFAULT PRIVILEGES
// that bring each such entry back to the built-in default, which drops it. Entries of
// other roles and entries IN SCHEMA are not read.
func (r *runner) globalDefaultPrivileges(ctx context.Context) ([]RunError, error) {
	rows, err := r.query(ctx, `WITH d AS (
	SELECT d.defaclobjtype AS t, d.defaclacl AS acl,
		pg_catalog.acldefault(CASE d.defaclobjtype WHEN 'S' THEN 's' ELSE d.defaclobjtype END, d.defaclrole) AS dflt
	FROM pg_catalog.pg_default_acl d
	WHERE d.defaclnamespace OPERATOR(pg_catalog.=) 0
		AND d.defaclrole OPERATOR(pg_catalog.=) (SELECT oid FROM pg_catalog.pg_roles WHERE rolname OPERATOR(pg_catalog.=) CURRENT_USER)
), e AS (
	SELECT d.t, 'REVOKE' AS action, a.grantee, a.privilege_type, a.is_grantable
	FROM d CROSS JOIN LATERAL pg_catalog.aclexplode(d.acl) a
	WHERE NOT EXISTS (SELECT 1 FROM pg_catalog.aclexplode(d.dflt) b WHERE b.grantee OPERATOR(pg_catalog.=) a.grantee
		AND b.privilege_type OPERATOR(pg_catalog.=) a.privilege_type AND b.is_grantable OPERATOR(pg_catalog.=) a.is_grantable)
	UNION ALL
	SELECT d.t, 'GRANT', b.grantee, b.privilege_type, b.is_grantable
	FROM d CROSS JOIN LATERAL pg_catalog.aclexplode(d.dflt) b
	WHERE NOT EXISTS (SELECT 1 FROM pg_catalog.aclexplode(d.acl) a WHERE b.grantee OPERATOR(pg_catalog.=) a.grantee
		AND b.privilege_type OPERATOR(pg_catalog.=) a.privilege_type AND b.is_grantable OPERATOR(pg_catalog.=) a.is_grantable)
)
SELECT e.t::pg_catalog.text, e.action,
	CASE WHEN e.grantee OPERATOR(pg_catalog.=) 0 THEN 'PUBLIC' ELSE pg_catalog.quote_ident(pg_catalog.pg_get_userbyid(e.grantee)::pg_catalog.text) END,
	pg_catalog.string_agg(e.privilege_type, ', ' ORDER BY e.privilege_type COLLATE "C"),
	(e.action OPERATOR(pg_catalog.=) 'GRANT' AND e.is_grantable)::pg_catalog.text,
	pg_catalog.quote_ident(CURRENT_USER::pg_catalog.text)
FROM e
GROUP BY 1, 2, 3, 5
ORDER BY 1, e.action DESC, 3, 5`)
	if err != nil {
		return nil, err
	}
	var out []RunError
	for _, row := range rows {
		objects, role := defaultPrivilegeObjects[row[0]], row[5]
		if objects == "" {
			out = append(out, RunError{Message: fmt.Sprintf(
				"the role %s, which runs the migrations, has a global default privilege on a kind of object this runner does not know; remove it as %s or a superuser, then run again", role, role)})
			continue
		}
		fix := fmt.Sprintf("ALTER DEFAULT PRIVILEGES FOR ROLE %s REVOKE %s ON %s FROM %s;", role, row[3], objects, row[2])
		if row[1] == "GRANT" {
			fix = fmt.Sprintf("ALTER DEFAULT PRIVILEGES FOR ROLE %s GRANT %s ON %s TO %s", role, row[3], objects, row[2])
			if row[4] == "true" {
				fix += " WITH GRANT OPTION"
			}
			fix += ";"
		}
		out = append(out, RunError{Fix: fix, Message: fmt.Sprintf(
			"the role %s, which runs the migrations, has a global default privilege on %s (ALTER DEFAULT PRIVILEGES without IN SCHEMA), so every object a step creates would get privileges the declared schema does not have; run %s as %s or a superuser, then run again",
			role, strings.ToLower(objects), fix, role)})
	}
	return out, nil
}
