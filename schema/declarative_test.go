package schema

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// The declarative fixture: v1 -> v2 -> v3 on the main line and v2b forking after v1.
// v2's step holds a statement that runs alone, so it runs statement by statement; v3's
// step creates a function before the table its body reads.
var (
	declV1 = []string{"CREATE TABLE public.orders (id bigint PRIMARY KEY, note text)"}
	declV2 = []string{
		"ALTER TABLE public.orders ADD COLUMN total numeric",
		"CREATE INDEX CONCURRENTLY orders_total ON public.orders (total)",
		"CREATE TABLE public.audit (id bigint)",
	}
	declV3 = []string{
		"CREATE FUNCTION public.item_count() RETURNS bigint LANGUAGE sql AS $$SELECT count(*) FROM public.items$$",
		"CREATE TABLE public.items (id bigint PRIMARY KEY, order_id bigint REFERENCES public.orders (id))",
	}
	declV2b = []string{"CREATE TABLE public.coupons (code text PRIMARY KEY)"}
)

// createScript is what an empty database runs to reach a version: the steps of its
// line with every statement transactional.
func createScript(steps ...[]string) []string {
	var out []string
	for _, s := range steps {
		for _, stmt := range s {
			out = append(out, strings.Replace(stmt, " CONCURRENTLY", "", 1))
		}
	}
	return out
}

type declFixture struct {
	h map[string]CatalogHash
}

var (
	declFixtureOnce sync.Once
	declFixtureVal  declFixture
)

// fixture hashes each version's schema loaded into a scratch database.
func fixture(t *testing.T) declFixture {
	t.Helper()
	testDatabaseURL(t) // skips here, outside the Once, when no database is configured
	declFixtureOnce.Do(func() {
		f := declFixture{h: map[string]CatalogHash{}}
		for ref, steps := range map[string][][]string{
			"v1": {declV1}, "v2": {declV1, declV2}, "v3": {declV1, declV2, declV3}, "v2b": {declV1, declV2b},
		} {
			d := newTestDB(t)
			d.exec("SET check_function_bodies = off")
			for _, s := range createScript(steps...) {
				d.exec(s)
			}
			f.h[ref] = mustHash(t, d.db, nil)
		}
		declFixtureVal = f
	})
	if declFixtureVal.h == nil {
		t.Fatal("the declarative fixture could not be built")
	}
	return declFixtureVal
}

func (f declFixture) versions() []DeclarativeVersion {
	return []DeclarativeVersion{
		{Ref: "v1", DeclaredHash: declared("v1"), Declared: createScript(declV1), Step: stmts(declV1)},
		{Ref: "v2", Parent: "v1", DeclaredHash: declared("v2"), Declared: createScript(declV1, declV2), Step: stmts(declV2)},
		{Ref: "v3", Parent: "v2", DeclaredHash: declared("v3"), Declared: createScript(declV1, declV2, declV3), Step: stmts(declV3)},
		{Ref: "v2b", Parent: "v1", DeclaredHash: declared("v2b"), Declared: createScript(declV1, declV2b), Step: stmts(declV2b)},
	}
}

// declared is a test declared hash, distinct per name.
func declared(name string) DeclaredHash { return DeclaredHash{Algorithm: "test-1", Digest: name} }

func (f declFixture) input(target string) DeclarativeInput {
	creates := map[string][]string{
		"v1": createScript(declV1), "v2": createScript(declV1, declV2),
		"v3": createScript(declV1, declV2, declV3), "v2b": createScript(declV1, declV2b),
	}
	return DeclarativeInput{Target: target, Versions: f.versions(), CreateScript: stmts(creates[target])}
}

func (d *testDB) declare(in DeclarativeInput) run {
	d.t.Helper()
	return d.declareOn(d.db, in)
}

func (d *testDB) declareOn(db *sql.DB, in DeclarativeInput) run {
	d.t.Helper()
	var log bytes.Buffer
	in.Log = &log
	if in.Approval == "" {
		in.Approval = ApproveAll
	}
	if in.hooks == nil {
		in.hooks = fastHooks()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res, err := ApplyDeclarative(ctx, db, in)
	if (err != nil) != (res.Verdict == VerdictFailed || res.Verdict == VerdictRefused) {
		d.t.Fatalf("ApplyDeclarative error = %v with verdict %q; want an error exactly for failed and refused", err, res.Verdict)
	}
	return run{res: res, err: err, log: log.String()}
}

// ledgerRows returns "<name without the run> kind status done" for every ledger row.
func (d *testDB) ledgerRows() []string {
	d.t.Helper()
	return d.strings(`SELECT split_part(name, '@', 1) || ' ' || kind || ' ' || status || ' ' || statements_done FROM zentoris.schema_migrations ORDER BY applied_at NULLS LAST, name`)
}

func (d *testDB) wantHash(t *testing.T, want CatalogHash) {
	t.Helper()
	if got := mustHash(t, d.db, nil); got != want {
		t.Fatalf("hash = %+v, want %+v", got, want)
	}
}

func TestDeclarativeLineagesConverge(t *testing.T) {
	f := fixture(t)

	// v1 -> v3 on one database.
	a := newTestDB(t)
	r := a.declare(f.input("v1"))
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "lineage", r.res.Lineage.Match, LineageEmpty)
	wantEqual(t, "steps", stepNames(r.res.Steps), []string{"create:v1"})
	if !r.res.EmptyDatabase {
		t.Fatal("EmptyDatabase = false for an empty database")
	}
	r = a.declare(f.input("v3"))
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "lineage", *r.res.Lineage, LineageResult{Live: ptr(f.h["v1"]), Match: LineageAncestor, Version: "v1"})
	wantEqual(t, "steps", stepNames(r.res.Steps), []string{"v2", "v3"})
	if r.res.Steps[0].Transactional || !r.res.Steps[1].Transactional {
		t.Fatalf("transactional = %v, %v; want false (CONCURRENTLY) then true", r.res.Steps[0].Transactional, r.res.Steps[1].Transactional)
	}
	a.wantHash(t, f.h["v3"])
	wantEqual(t, "ledger", a.ledgerRows(), []string{
		"create:v1 declarative-create applied 1", "step:v2 declarative-step applied 3", "step:v3 declarative-step applied 2"})
	wantEqual(t, "recorded version", a.strings(`SELECT version || ' ' || digest FROM zentoris.schema_catalog`), []string{"v3 " + f.h["v3"].Digest})

	// v2 -> v3 on another.
	b := newTestDB(t)
	wantVerdict(t, b.declare(f.input("v2")), VerdictApplied)
	b.wantHash(t, f.h["v2"])
	r = b.declare(f.input("v3"))
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "steps", stepNames(r.res.Steps), []string{"v3"})
	b.wantHash(t, f.h["v3"])

	// The target again: nothing to do.
	r = b.declare(f.input("v3"))
	wantVerdict(t, r, VerdictUpToDate)
	wantEqual(t, "lineage", r.res.Lineage.Match, LineageTarget)
	wantEqual(t, "steps", len(r.res.Steps), 0)
}

func ptr[T any](v T) *T { return &v }

func TestDeclarativeAheadOfTargetRunsNothing(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	wantVerdict(t, d.declare(f.input("v3")), VerdictApplied)
	before := d.ledgerRows()
	r := d.declare(f.input("v2"))
	wantVerdict(t, r, VerdictUpToDate)
	wantEqual(t, "lineage", *r.res.Lineage, LineageResult{Live: ptr(f.h["v3"]), Match: LineageDescendant, Version: "v3"})
	if len(r.res.Notes) != 1 || r.res.Notes[0].Rule != noteSchemaAhead {
		t.Fatalf("notes = %+v, want one %s note", r.res.Notes, noteSchemaAhead)
	}
	wantEqual(t, "steps", len(r.res.Steps), 0)
	wantEqual(t, "ledger", d.ledgerRows(), before)
	d.wantHash(t, f.h["v3"])
}

func TestDeclarativeDivergedLineRefused(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	wantVerdict(t, d.declare(f.input("v2b")), VerdictApplied)
	r := d.declare(f.input("v3"))
	wantVerdict(t, r, VerdictRefused)
	wantEqual(t, "lineage", *r.res.Lineage, LineageResult{Live: ptr(f.h["v2b"]), Match: LineageDiverged, Version: "v2b", ForkPoint: "v1"})
	if !strings.Contains(r.err.Error(), "the lines fork after version v1") {
		t.Fatalf("error = %v; want it to name the fork point", r.err)
	}
	d.wantHash(t, f.h["v2b"])
}

func TestDeclarativeUndeclaredTableIsDrift(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
	d.exec("CREATE TABLE public.extra (id int)")
	r := d.declare(f.input("v2"))
	wantVerdict(t, r, VerdictRefused)
	wantEqual(t, "lineage match", r.res.Lineage.Match, LineageNone)
	if r.res.Drift == nil {
		t.Fatalf("no drift difference; errors %+v", r.res.Errors)
	}
	wantEqual(t, "drift", *r.res.Drift, DriftResult{Baseline: "v1", Changes: []DriftChange{
		{Change: "added", Category: "acl", Object: "relation public.extra"},
		{Change: "added", Category: "column", Object: "public.extra id"},
		{Change: "added", Category: "table", Object: "public.extra"},
	}})
	if !strings.Contains(r.err.Error(), "drifted from version v1") {
		t.Fatalf("error = %v", r.err)
	}
	if d.exists("public.audit") {
		t.Fatal("a refused run applied v2's step")
	}
}

func TestDeclarativeDifferenceIsBounded(t *testing.T) {
	from := &catalog{rows: map[string][]catalogRow{}}
	to := &catalog{rows: map[string][]catalogRow{}}
	for i := range maxDriftChanges + 5 {
		to.rows["table"] = append(to.rows["table"], row("public.t"+strings.Repeat("x", i)))
	}
	from.rows["comment"] = []catalogRow{row("table", "public.a", "secret text")}
	to.rows["comment"] = []catalogRow{row("table", "public.a", "other text")}
	res := driftResult("v1", from, to)
	wantEqual(t, "changes", len(res.Changes), maxDriftChanges)
	wantEqual(t, "omitted", res.Omitted, 6)
	wantEqual(t, "first", res.Changes[0], DriftChange{Change: "changed", Category: "comment", Object: "table public.a"})

	// Whatever the rows hold: a category the hash does not read is never compared, an
	// object's name is cut, and the changes stop at a total size.
	from = &catalog{rows: map[string][]catalogRow{"invented": {row("free text")}}}
	to = &catalog{rows: map[string][]catalogRow{}}
	for i := range 150 {
		to.rows["table"] = append(to.rows["table"], row(fmt.Sprintf("public.t%03d%s\x01", i, strings.Repeat("\u00e9", 9000))))
	}
	res = driftResult("v1", from, to)
	size := 0
	for _, c := range res.Changes {
		if c.Category != "table" || len(c.Object) > maxDriftObjectBytes || !utf8.ValidString(c.Object) || strings.ContainsRune(c.Object, 1) {
			t.Fatalf("change %q (%d bytes) is not bounded", c.Object[:20], len(c.Object))
		}
		size += len(c.Change) + len(c.Category) + len(c.Object)
	}
	if size > maxDriftBytes || res.Omitted == 0 || len(res.Changes)+res.Omitted != 150 {
		t.Fatalf("%d changes of %d bytes, %d omitted; want at most %d bytes and the rest omitted", len(res.Changes), size, res.Omitted, maxDriftBytes)
	}
}

func TestDeclarativeAdoptsTheTargetByItsReference(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	for _, s := range createScript(declV1, declV2) {
		d.exec(s)
	}
	r := d.declare(f.input("v2"))
	wantVerdict(t, r, VerdictUpToDate)
	wantEqual(t, "adopted", *r.res.Adopted, AdoptionResult{Tool: "hash", Version: "v2", Files: 1})
	wantEqual(t, "lineage", *r.res.Lineage, LineageResult{Live: ptr(f.h["v2"]), Match: LineageTarget, Version: "v2"})
	wantEqual(t, "recorded", r.res.Recorded, []RecordedVersion{{Version: "v2", CatalogHash: f.h["v2"]}})
	wantEqual(t, "ledger", d.ledgerRows(), []string{"adopt:v2 declarative-adopted applied 0"})
	wantEqual(t, "recorded version", d.strings(`SELECT version || ' ' || digest FROM zentoris.schema_catalog`), []string{"v2 " + f.h["v2"].Digest})

	// From the recorded version on, the run walks the line.
	r = d.declare(f.input("v3"))
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "steps", stepNames(r.res.Steps), []string{"v3"})
	d.wantHash(t, f.h["v3"])
}

func TestDeclarativeAdoptsOnlyAtTheTarget(t *testing.T) {
	f := fixture(t)
	// An ancestor's schema is not the target's: with no record, the run cannot tell it.
	d := newTestDB(t)
	for _, s := range createScript(declV1, declV2) {
		d.exec(s)
	}
	r := d.declare(f.input("v3"))
	wantVerdict(t, r, VerdictRefused)
	wantEqual(t, "lineage", *r.res.Lineage, LineageResult{Live: ptr(f.h["v2"]), Match: LineageNone})
	if r.res.Drift == nil || !strings.Contains(r.err.Error(), "cannot be adopted") || !strings.Contains(r.err.Error(), "differs from the target's schema") {
		t.Fatalf("drift %+v, error %v", r.res.Drift, r.err)
	}
	wantEqual(t, "difference from the target", *r.res.Drift, DriftResult{Baseline: "v3", Changes: []DriftChange{
		{Change: "removed", Category: "acl", Object: "function public.item_count()"},
		{Change: "removed", Category: "acl", Object: "relation public.items"},
		{Change: "removed", Category: "column", Object: "public.items id"},
		{Change: "removed", Category: "column", Object: "public.items order_id"},
		{Change: "removed", Category: "constraint", Object: "public.items items_order_id_fkey"},
		{Change: "removed", Category: "constraint", Object: "public.items items_pkey"},
		{Change: "removed", Category: "function", Object: "public.item_count()"},
		{Change: "removed", Category: "index", Object: "public.items_pkey"},
		{Change: "removed", Category: "table", Object: "public.items"},
	}})
	if d.exists("zentoris.schema_migrations") || d.exists("public.items") {
		t.Fatal("a refused adoption changed the database")
	}

	// Nor is a schema of no version.
	e := newTestDB(t)
	e.exec("CREATE TABLE public.other (id int)")
	r = e.declare(f.input("v1"))
	wantVerdict(t, r, VerdictRefused)
	if r.res.Drift == nil || !strings.Contains(r.err.Error(), "cannot be adopted") {
		t.Fatalf("drift %+v, error %v", r.res.Drift, r.err)
	}
	wantEqual(t, "difference from the target", *r.res.Drift, DriftResult{Baseline: "v1", Changes: []DriftChange{
		{Change: "removed", Category: "acl", Object: "relation public.orders"},
		{Change: "added", Category: "acl", Object: "relation public.other"},
		{Change: "removed", Category: "column", Object: "public.orders id"},
		{Change: "removed", Category: "column", Object: "public.orders note"},
		{Change: "added", Category: "column", Object: "public.other id"},
		{Change: "removed", Category: "constraint", Object: "public.orders orders_pkey"},
		{Change: "removed", Category: "index", Object: "public.orders_pkey"},
		{Change: "removed", Category: "table", Object: "public.orders"},
		{Change: "added", Category: "table", Object: "public.other"},
	}})
	if e.exists("zentoris.schema_migrations") {
		t.Fatal("a refused adoption created the ledger")
	}
}

func TestReadCatalogRoundTrips(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	for _, s := range createScript(declV1, declV2) {
		d.exec(s)
	}
	h, rows, err := ReadCatalog(context.Background(), d.db, nil)
	if err != nil || h != f.h["v2"] {
		t.Fatalf("ReadCatalog = %+v, %v; want v2's hash", h, err)
	}
	b, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	var back StoredCatalog
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if got := catalogFrom(h.ServerMajor, back).hash(); got != h {
		t.Fatalf("the JSON rows hash to %+v, want %+v", got, h)
	}
	if _, _, err := ReadCatalog(context.Background(), d.db, []string{"pg_catalog"}); !errors.Is(err, ErrInvalidNamespace) {
		t.Fatalf("err = %v, want ErrInvalidNamespace", err)
	}
}

func TestDeclarativeResumesFromStatement(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
	in := f.input("v3")
	in.hooks = fastHooks()
	in.hooks.afterUnit = func(file string, done int, pid uint32) {
		if strings.HasPrefix(file, "step:v2@") && done == 2 {
			d.exec(`SELECT pg_terminate_backend($1)`, int(pid))
		}
	}
	r := d.declare(in)
	wantVerdict(t, r, VerdictFailed)
	wantEqual(t, "ledger after crash", d.ledgerRows(), []string{"create:v1 declarative-create applied 1", "step:v2 declarative-step running 2"})

	r = d.declare(f.input("v3"))
	wantVerdict(t, r, VerdictApplied)
	if l := r.res.Lineage; l.Match != LineageResuming || l.Version != "v2" || l.Live == nil {
		t.Fatalf("lineage = %+v; want resuming v2 with the live hash", l)
	}
	wantEqual(t, "steps", stepNames(r.res.Steps), []string{"v2", "v3"})
	wantEqual(t, "resumed from", r.res.Steps[0].ResumedFrom, 2)
	d.wantHash(t, f.h["v3"])

	// A stored step whose statements already run differ is refused, not regenerated.
	e := newTestDB(t)
	wantVerdict(t, e.declare(f.input("v1")), VerdictApplied)
	in = f.input("v2")
	in.hooks = fastHooks()
	in.hooks.afterUnit = func(file string, done int, pid uint32) {
		if done == 1 {
			e.exec(`SELECT pg_terminate_backend($1)`, int(pid))
		}
	}
	wantVerdict(t, e.declare(in), VerdictFailed)
	in = f.input("v2")
	in.Versions[1].Step = stmts(append([]string{"ALTER TABLE public.orders ADD COLUMN total integer"}, declV2[1:]...))
	r = e.declare(in)
	wantVerdict(t, r, VerdictRefused)
	if !strings.Contains(r.err.Error(), "differ from the stored step") {
		t.Fatalf("error = %v", r.err)
	}
}

func TestDeclarativeGlobalDefaultPrivilegeRefused(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	reader, other := d.role(), d.role()
	// role() lets them create in public, which the hash sees; this test needs no grant.
	d.exec("REVOKE CREATE ON SCHEMA public FROM " + reader + ", " + other)
	d.exec("ALTER DEFAULT PRIVILEGES GRANT SELECT, UPDATE ON TABLES TO " + reader)
	d.exec("ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC")
	// Another role's global row and this role's row IN SCHEMA are not this check's.
	d.exec("ALTER DEFAULT PRIVILEGES FOR ROLE " + other + " GRANT SELECT ON TABLES TO " + reader)
	d.exec("ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE ON SEQUENCES TO " + reader)
	role := d.strings("SELECT quote_ident(current_user)")[0]

	r := d.declare(f.input("v1"))
	wantVerdict(t, r, VerdictRefused)
	var fixes []string
	for _, e := range r.res.Errors {
		fixes = append(fixes, e.Fix)
	}
	wantEqual(t, "fixes", fixes, []string{
		"ALTER DEFAULT PRIVILEGES FOR ROLE " + role + " GRANT EXECUTE ON FUNCTIONS TO PUBLIC;",
		"ALTER DEFAULT PRIVILEGES FOR ROLE " + role + " REVOKE SELECT, UPDATE ON TABLES FROM " + reader + ";",
	})
	if !strings.Contains(r.res.Errors[1].Message, "global default privilege on tables") || !strings.Contains(r.log, fixes[1]) {
		t.Fatalf("message %q, log:\n%s", r.res.Errors[0].Message, r.log)
	}
	if d.exists("public.orders") || d.exists("zentoris.schema_migrations") {
		t.Fatal("a refused run changed the database")
	}

	// Running the printed statements removes the refusal.
	for _, fix := range fixes {
		d.exec(fix)
	}
	wantEqual(t, "global rows left", d.strings(`SELECT count(*)::text FROM pg_default_acl WHERE defaclnamespace = 0 AND defaclrole = (SELECT oid FROM pg_roles WHERE rolname = current_user)`), []string{"0"})
	d.exec("ALTER DEFAULT PRIVILEGES IN SCHEMA public REVOKE USAGE ON SEQUENCES FROM " + reader)
	wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
	d.wantHash(t, f.h["v1"])
}

func TestDeclarativeLatestAncestorWinsOnARepeatedDeclaredHash(t *testing.T) {
	f := fixture(t)
	revert := []string{"DROP INDEX public.orders_total", "DROP TABLE public.audit", "ALTER TABLE public.orders DROP COLUMN total"}
	v4 := []string{"CREATE TABLE public.notes (id int)"}
	hv4 := mustScratchHash(t, declV1, v4)
	versions := []DeclarativeVersion{
		{Ref: "v1", DeclaredHash: declared("v1"), Declared: declV1, Step: stmts(declV1)},
		{Ref: "v2", Parent: "v1", DeclaredHash: declared("v2"), Step: stmts(declV2)},
		{Ref: "v3r", Parent: "v2", DeclaredHash: declared("v1"), Step: stmts(revert)},
		{Ref: "v4", Parent: "v3r", DeclaredHash: declared("v4"), Declared: createScript(declV1, v4), Step: stmts(v4)},
	}
	d := newTestDB(t)
	wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
	r := d.declare(DeclarativeInput{Target: "v4", Versions: versions})
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "matched", r.res.Lineage.Version, "v3r")
	wantEqual(t, "steps", stepNames(r.res.Steps), []string{"v4"})
	d.wantHash(t, hv4)
}

func TestDeclarativeStepMissingItsHashLeavesNothing(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
	in := f.input("v3")
	in.Versions = []DeclarativeVersion{
		{Ref: "v1", DeclaredHash: declared("v1"), Step: stmts(declV1)},
		{Ref: "v3", Parent: "v1", DeclaredHash: declared("v3"), Declared: createScript(declV1, declV2, declV3), Step: stmts([]string{"CREATE TABLE public.audit (id bigint)"})},
	}
	for range 2 { // every run refuses the same way
		r := d.declare(in)
		wantVerdict(t, r, VerdictRefused)
		msg := r.res.Errors[0].Message
		if r.res.Errors[0].File != "v3" || r.res.Errors[0].Code != CodeStepMismatch || !strings.Contains(msg, "step v3 does not produce version v3's schema") ||
			!strings.Contains(msg, "rolled back") || strings.Contains(msg, "see drift") || strings.Contains(msg, "@") {
			t.Fatalf("error = %+v", r.res.Errors[0])
		}
		if r.res.Drift != nil || *r.res.Lineage.Live != f.h["v1"] {
			t.Fatalf("drift %+v, live %+v; want no drift at v1", r.res.Drift, r.res.Lineage.Live)
		}
		if d.exists("public.audit") {
			t.Fatal("the step's transaction committed although its hash is wrong")
		}
		wantEqual(t, "ledger", d.ledgerRows(), []string{"create:v1 declarative-create applied 1"})
		d.wantHash(t, f.h["v1"])
	}
}

func TestDeclarativeNeedsApproval(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	wantVerdict(t, d.declare(f.input("v2")), VerdictApplied)
	drop := []string{"DROP TABLE public.audit"}
	versions := append(f.versions()[:2], DeclarativeVersion{Ref: "v3d", Parent: "v2", DeclaredHash: declared("v3d"), Declared: createScript(declV1, declV2[:2]), Step: stmts(drop)})
	in := DeclarativeInput{Target: "v3d", Versions: versions, Approval: ApproveAdditiveOnly}
	r := d.declare(in)
	wantVerdict(t, r, VerdictNeedsApproval)
	wantEqual(t, "pending", r.res.Pending, []PendingStep{{Name: "v3d", Destructive: true, Approved: false}})
	in.Approved = []string{"v3d"}
	wantVerdict(t, d.declare(in), VerdictApplied)
	if d.exists("public.audit") {
		t.Fatal("the approved drop did not run")
	}

	// An empty database's create script never waits for approval.
	e := newTestDB(t)
	in = f.input("v2")
	in.Approval = ApproveNone
	wantVerdict(t, e.declare(in), VerdictApplied)
}

func TestDeclarativeAndVersionedLedgersExcludeEachOther(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT)}), VerdictApplied)
	r := d.declare(f.input("v1"))
	wantVerdict(t, r, VerdictRefused)
	if !strings.Contains(r.err.Error(), "holds versioned migrations") {
		t.Fatalf("error = %v", r.err)
	}

	e := newTestDB(t)
	wantVerdict(t, e.declare(f.input("v1")), VerdictApplied)
	r = e.apply(ApplyInput{Files: files("001_t.sql", createT)})
	wantVerdict(t, r, VerdictRefused)
	if !strings.Contains(r.err.Error(), "written by a declarative schema") {
		t.Fatalf("error = %v", r.err)
	}
}

func TestDeclarativeRunsOnOneConnection(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	d.db.SetMaxOpenConns(1)
	wantVerdict(t, d.declare(f.input("v2")), VerdictApplied)
	wantVerdict(t, d.declare(f.input("v3")), VerdictApplied)
	d.wantHash(t, f.h["v3"])
}

func TestDeclarativeRecordOfAnotherMajorIsNoRecord(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
	// As if recorded before the server's major was upgraded: hashes compare only within one.
	d.exec(`UPDATE zentoris.schema_catalog SET server_major = 13`)
	r := d.declare(f.input("v1"))
	wantVerdict(t, r, VerdictUpToDate)
	wantEqual(t, "lineage", *r.res.Lineage, LineageResult{Live: ptr(f.h["v1"]), Match: LineageTarget, Version: "v1"})
	if r.res.Adopted != nil || !strings.Contains(r.log, "was read on PostgreSQL 13") || !strings.Contains(r.log, "built the reference schema of v1") {
		t.Fatalf("adopted %+v, log:\n%s", r.res.Adopted, r.log)
	}
	wantEqual(t, "recorded again", d.strings(`SELECT version || ' ' || server_major FROM zentoris.schema_catalog`), []string{fmt.Sprintf("v1 %d", f.h["v1"].ServerMajor)})
	wantEqual(t, "ledger", d.ledgerRows(), []string{"create:v1 declarative-create applied 1"})
}

func TestDeclarativeInputRefusals(t *testing.T) {
	var f declFixture
	good := func() DeclarativeInput { in := f.input("v3"); in.Approval = ApproveAll; return in }
	cases := []struct {
		name string
		edit func(*DeclarativeInput)
		want string
	}{
		{"unknown target", func(in *DeclarativeInput) { in.Target = "v9" }, "the target must be a version"},
		{"bad ref", func(in *DeclarativeInput) { in.Versions[3].Ref = "bad ref" }, "refs are not valid"},
		{"duplicate ref", func(in *DeclarativeInput) { in.Versions[3].Ref = "v2" }, "lists version v2 twice"},
		{"bad declared digest", func(in *DeclarativeInput) { in.Versions[0].DeclaredHash.Digest = "a b" }, "1 declared hashes are not valid"},
		{"no declared algorithm", func(in *DeclarativeInput) { in.Versions[1].DeclaredHash.Algorithm = "" }, "1 declared hashes are not valid"},
		{"no target declared", func(in *DeclarativeInput) { in.Versions[2].Declared = nil }, "the target's declared schema is missing"},
		{"two declared statements in one entry", func(in *DeclarativeInput) { in.Versions[3].Declared = []string{"SELECT 1; SELECT 2"} }, "declared:v2b: the declared schema is refused: statement 1 must hold exactly one"},
		{"declared session setting", func(in *DeclarativeInput) {
			in.Versions[2].Declared = append(in.Versions[2].Declared, "SET search_path = other")
		}, "declared:v3: the declared schema is refused: statement 7: SET changes the session"},
		{"declared transaction control", func(in *DeclarativeInput) { in.Versions[1].Declared = []string{"BEGIN"} }, "declared:v2: the declared schema is refused"},
		{"declared size", func(in *DeclarativeInput) {
			in.Versions[0].Declared = []string{"SELECT '" + strings.Repeat("x", MaxFileBytes) + "'"}
		}, "declared:v1: the declared schema is refused: the file is"},
		{"declared total size", func(in *DeclarativeInput) {
			for i := range in.Versions {
				in.Versions[i].Declared = []string{"SELECT '" + strings.Repeat("x", MaxFileBytes-20) + "'"}
			}
			in.Versions[0].Declared = append(in.Versions[0].Declared, in.Versions[0].Declared[0])
		}, "the lineage's declared schemas total"},
		{"cycle", func(in *DeclarativeInput) { in.Versions[0].Parent = "v3" }, "form a cycle"},
		{"two statements in one entry", func(in *DeclarativeInput) { in.Versions[2].Step = stmts([]string{"SELECT 1; SELECT 2"}) }, "statement 1 must hold exactly one"},
		{"transaction control", func(in *DeclarativeInput) { in.Versions[2].Step = stmts([]string{"COMMIT"}) }, "the step is refused"},
		{"create script", func(in *DeclarativeInput) { in.CreateScript = stmts([]string{""}) }, "the create script is refused"},
		{"namespace", func(in *DeclarativeInput) { in.Namespaces = []string{"zentoris"} }, "can never be owned"},
		{"approval", func(in *DeclarativeInput) { in.Approval = "some" }, "approval rule"},
		{"off-line step size", func(in *DeclarativeInput) { in.Versions[3].Step = stmts([]string{strings.Repeat("-", MaxFileBytes)}) }, "the step is 2097155 bytes"},
		{"total size", func(in *DeclarativeInput) {
			for i := range in.Versions {
				in.Versions[i].Step = stmts([]string{"SELECT '" + strings.Repeat("x", MaxFileBytes-20) + "'"})
			}
			in.CreateScript = in.Versions[0].Step
		}, "the lineage's steps and create script total"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := good()
			c.edit(&in)
			// Refused before connecting: a nil handle is never used.
			res, err := ApplyDeclarative(context.Background(), nil, in)
			if res.Verdict != VerdictRefused || err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("verdict %q, error %v; want refused with %q", res.Verdict, err, c.want)
			}
		})
	}
}

func TestParseStepRunsAloneOnlyWhenNeeded(t *testing.T) {
	step, msg := parseStep(stmts(declV2))
	if msg != "" || step.transactional || len(step.stmts) != 3 || !step.stmts[1].RunsAlone {
		t.Fatalf("v2: %q %+v", msg, step)
	}
	step, msg = parseStep(stmts(declV3))
	if msg != "" || !step.transactional || step.destructive {
		t.Fatalf("v3: %q %+v", msg, step)
	}
	step, msg = parseStep(stmts([]string{"ALTER TABLE public.orders DROP COLUMN note -- trailing comment"}))
	if msg != "" || !step.destructive || len(step.stmts) != 1 {
		t.Fatalf("drop: %q %+v", msg, step)
	}
	// A directive in the first entry is the entry's comment, not the step's header.
	step, msg = parseStep(stmts([]string{"-- zentoris:txmode none\nSET search_path = public", "CREATE TABLE public.t (id int)"}))
	if msg != "" || !step.transactional || len(step.stmts) != 2 {
		t.Fatalf("directive: %q %+v", msg, step)
	}
	wantEqual(t, "ledger ref", ledgerRef(kindDeclarativeStep, ledgerName(kindDeclarativeStep, "a:b.c", "run-1")), "a:b.c")
}

func TestDeclarativeGrantToMissingRoleFailsItsStep(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
	in := f.input("v2")
	in.Versions[1].Step = stmts([]string{"CREATE TABLE public.audit (id bigint)", "GRANT SELECT ON public.audit TO ztr_role_missing"})
	r := d.declare(in)
	wantVerdict(t, r, VerdictFailed)
	wantEqual(t, "error", r.res.Errors[0], RunError{SQLState: "42704", Condition: "undefined_object", File: "v2", Statement: 2})
	if d.exists("public.audit") {
		t.Fatal("the failed step left its table")
	}
}

func TestDeclarativeStatementwiseStepIsCheckedBeforeItIsRecorded(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
	in := f.input("v2")
	in.hooks = fastHooks()
	in.hooks.afterUnit = func(file string, done int, _ uint32) {
		if done == 1 {
			d.exec("CREATE TABLE public.sneaky (id int)")
		}
	}
	first := d.declare(in)
	wantVerdict(t, first, VerdictRefused)
	e := first.res.Errors[0]
	if e.File != "v2" || !strings.Contains(e.Message, "step v2 does not produce version v2's schema") ||
		!strings.Contains(e.Message, "partly applied at statement 3 of 3") || !strings.Contains(e.Message, "(see drift") ||
		strings.Contains(e.Message, "@") {
		t.Fatalf("error = %+v", e)
	}
	live := mustHash(t, d.db, nil)
	if first.res.Lineage.Live == nil || *first.res.Lineage.Live != live {
		t.Fatalf("live = %+v, want %+v", first.res.Lineage.Live, live)
	}
	drift := first.res.Drift
	if drift == nil || drift.Baseline != "v1" || drift.Step != "v2" || drift.StatementsDone != 3 ||
		!slices.Contains(drift.Changes, DriftChange{Change: "added", Category: "table", Object: "public.sneaky"}) ||
		!slices.Contains(drift.Changes, DriftChange{Change: "added", Category: "table", Object: "public.audit"}) {
		t.Fatalf("drift = %+v", drift)
	}
	wantEqual(t, "ledger", d.ledgerRows(), []string{"create:v1 declarative-create applied 1", "step:v2 declarative-step running 3"})
	wantEqual(t, "recorded", d.strings(`SELECT version || ' ' || split_part(step, '@', 1) || ' ' || statements_done || ' ' || mismatch FROM zentoris.schema_catalog`),
		[]string{"v1 step:v2 3 true"})

	// Every run after it refuses the same way, without running anything.
	again := d.declare(f.input("v2"))
	wantVerdict(t, again, VerdictRefused)
	wantEqual(t, "errors again", again.res.Errors, first.res.Errors)
	wantEqual(t, "drift again", *again.res.Drift, *drift)
	wantEqual(t, "lineage again", *again.res.Lineage, LineageResult{Live: &live, Match: LineageResuming, Version: "v2"})

	// The schema made the version's records the step.
	d.exec("DROP TABLE public.sneaky")
	r := d.declare(f.input("v2"))
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "resumed from", r.res.Steps[0].ResumedFrom, 3)
	wantEqual(t, "ledger", d.ledgerRows(), []string{"create:v1 declarative-create applied 1", "step:v2 declarative-step applied 3"})
	wantEqual(t, "recorded", d.strings(`SELECT version || ' ' || coalesce(step, '-') || ' ' || mismatch FROM zentoris.schema_catalog`), []string{"v2 - false"})
	d.wantHash(t, f.h["v2"])
}

func TestDeclarativeWrongStoredStepRefusesUntilTheSchemaGoesBack(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
	in := f.input("v2")
	in.Versions[1].Declared = createScript(declV1, declV2b) // the stored step does not produce this schema
	first := d.declare(in)
	wantVerdict(t, first, VerdictRefused)
	if !strings.Contains(first.err.Error(), "partly applied at statement 3 of 3") || first.res.Drift == nil {
		t.Fatalf("error %v, drift %+v", first.err, first.res.Drift)
	}
	again := d.declare(in)
	wantVerdict(t, again, VerdictRefused)
	wantEqual(t, "errors again", again.res.Errors, first.res.Errors)
	wantEqual(t, "drift again", *again.res.Drift, *first.res.Drift)

	// Back at the parent's schema, the step starts over - and refuses the same way.
	d.exec("DROP INDEX public.orders_total")
	d.exec("DROP TABLE public.audit")
	d.exec("ALTER TABLE public.orders DROP COLUMN total")
	d.wantHash(t, f.h["v1"])
	r := d.declare(in)
	wantVerdict(t, r, VerdictRefused)
	if !strings.Contains(r.log, "starting v2 over") || !strings.Contains(r.err.Error(), "partly applied at statement 3 of 3") {
		t.Fatalf("error %v, log:\n%s", r.err, r.log)
	}
	wantEqual(t, "ledger", d.ledgerRows(), []string{"create:v1 declarative-create applied 1", "step:v2 declarative-step running 3"})
}

func TestDeclarativeResumeAfterDriftRunsNothing(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
	in := f.input("v2")
	in.hooks = fastHooks()
	in.hooks.afterUnit = func(file string, done int, pid uint32) {
		if done == 1 {
			d.exec(`SELECT pg_terminate_backend($1)`, int(pid))
		}
	}
	wantVerdict(t, d.declare(in), VerdictFailed)
	d.exec("CREATE TABLE public.extra (id int)")

	for range 2 {
		r := d.declare(f.input("v2"))
		wantVerdict(t, r, VerdictRefused)
		if e := r.res.Errors[0]; e.File != "v2" || !strings.Contains(e.Message, "partly applied at statement 1 of 3") {
			t.Fatalf("error = %+v", e)
		}
		wantEqual(t, "drift", *r.res.Drift, DriftResult{Baseline: "v1", Step: "v2", StatementsDone: 1, Changes: []DriftChange{
			{Change: "added", Category: "acl", Object: "relation public.extra"},
			{Change: "added", Category: "column", Object: "public.extra id"},
			{Change: "added", Category: "table", Object: "public.extra"},
		}})
		if r.res.Lineage.Live == nil || r.res.Lineage.Match != LineageResuming {
			t.Fatalf("lineage = %+v", r.res.Lineage)
		}
		if d.exists("public.orders_total") || d.exists("public.audit") {
			t.Fatal("statements 2 and 3 ran on a schema that changed")
		}
		wantEqual(t, "ledger", d.ledgerRows(), []string{"create:v1 declarative-create applied 1", "step:v2 declarative-step running 1"})
	}

	d.exec("DROP TABLE public.extra")
	r := d.declare(f.input("v2"))
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "resumed from", r.res.Steps[0].ResumedFrom, 1)
	d.wantHash(t, f.h["v2"])
}

func TestDeclarativeResumeRunsEachStatementOnce(t *testing.T) {
	f := fixture(t)
	// Inserts leave the hash alone: after the first the schema is still the parent's,
	// after the index it is already the version's.
	step := []string{
		"INSERT INTO public.orders VALUES (1, 'a')",
		"CREATE INDEX CONCURRENTLY orders_note ON public.orders (note)",
		"INSERT INTO public.orders VALUES (2, 'b')",
	}
	in := DeclarativeInput{Target: "v2n", Versions: []DeclarativeVersion{
		{Ref: "v1", DeclaredHash: declared("v1"), Declared: createScript(declV1), Step: stmts(declV1)},
		{Ref: "v2n", Parent: "v1", DeclaredHash: declared("v2n"), Declared: createScript(declV1, step[1:2]), Step: stmts(step)},
	}}
	for _, crashAfter := range []int{1, 2} {
		t.Run(fmt.Sprint(crashAfter), func(t *testing.T) {
			d := newTestDB(t)
			wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
			crash := in
			crash.hooks = fastHooks()
			crash.hooks.afterUnit = func(file string, done int, pid uint32) {
				if done == crashAfter {
					d.exec(`SELECT pg_terminate_backend($1)`, int(pid))
				}
			}
			wantVerdict(t, d.declare(crash), VerdictFailed)
			r := d.declare(in)
			wantVerdict(t, r, VerdictApplied)
			wantEqual(t, "resumed from", r.res.Steps[0].ResumedFrom, crashAfter)
			wantEqual(t, "rows", d.strings(`SELECT string_agg(id::text, ',' ORDER BY id) FROM public.orders`), []string{"1,2"})
		})
	}
}

func TestDeclarativeParentIsCheckedBeforeTheFirstStep(t *testing.T) {
	f := fixture(t)
	// v2's step runs statement by statement; v3x's, straight after v1, in one transaction.
	v3x := DeclarativeInput{Target: "v3x", Versions: []DeclarativeVersion{
		{Ref: "v1", DeclaredHash: declared("v1"), Step: stmts(declV1)},
		{Ref: "v3x", Parent: "v1", DeclaredHash: declared("v3x"), Declared: createScript(declV1, declV3), Step: stmts(declV3)},
	}}
	for _, in := range []DeclarativeInput{f.input("v2"), v3x} {
		t.Run(in.Target, func(t *testing.T) {
			d := newTestDB(t)
			wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
			d.declareAfterPlanDrift(t, in, in.Target)
		})
	}
}

// declareAfterPlanDrift runs in with a table created after planning, before the first
// step, and checks that the run refuses with the difference and applies nothing.
func (d *testDB) declareAfterPlanDrift(t *testing.T, in DeclarativeInput, step string) {
	t.Helper()
	in.hooks = fastHooks()
	in.hooks.afterPlan = func() { d.exec("CREATE TABLE public.sneaky (id int)") }
	r := d.declare(in)
	wantVerdict(t, r, VerdictRefused)
	if e := r.res.Errors[0]; e.File != step || !strings.Contains(e.Message, "before step "+step+" it does not have the hash of version v1") {
		t.Fatalf("error = %+v", e)
	}
	wantEqual(t, "drift", *r.res.Drift, DriftResult{Baseline: "v1", Changes: []DriftChange{
		{Change: "added", Category: "acl", Object: "relation public.sneaky"},
		{Change: "added", Category: "column", Object: "public.sneaky id"},
		{Change: "added", Category: "table", Object: "public.sneaky"},
	}})
	wantEqual(t, "ledger", d.ledgerRows(), []string{"create:v1 declarative-create applied 1"})
	if d.exists("public.audit") || d.exists("public.items") {
		t.Fatal("a step ran on a schema that changed")
	}
}

// mustScratchHash hashes the schema the steps' create script loads into a new database.
func mustScratchHash(t *testing.T, steps ...[]string) CatalogHash {
	t.Helper()
	d := newTestDB(t)
	d.exec("SET check_function_bodies = off")
	for _, s := range createScript(steps...) {
		d.exec(s)
	}
	return mustHash(t, d.db, nil)
}

func TestDeclarativeForgedBaselineIsBounded(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
	// Whoever can write the ledger can store any rows with a matching digest.
	forged := StoredCatalog{"invented-category": {{ptr(strings.Repeat("free text ", 2000))}}}
	for i := range 300 {
		forged["table"] = append(forged["table"], []*string{ptr(fmt.Sprintf("public.f%03d %s", i, strings.Repeat("x", 17000)))})
	}
	major := f.h["v1"].ServerMajor
	b, err := json.Marshal(forged)
	if err != nil {
		t.Fatal(err)
	}
	d.exec(`UPDATE zentoris.schema_catalog SET catalog = $1, digest = $2`, string(b), catalogFrom(major, forged).hash().Digest)
	d.exec("CREATE TABLE public.extra (id int)")

	r := d.declare(f.input("v2"))
	wantVerdict(t, r, VerdictRefused)
	if r.res.Drift == nil || r.res.Drift.Omitted == 0 {
		t.Fatalf("drift = %+v", r.res.Drift)
	}
	size := 0
	for _, c := range r.res.Drift.Changes {
		if !knownCategories[c.Category] || len(c.Object) > maxDriftObjectBytes || strings.Contains(c.Object, "free text") {
			t.Fatalf("change %s %q (%d bytes) is not bounded", c.Category, c.Object[:min(len(c.Object), 40)], len(c.Object))
		}
		size += len(c.Change) + len(c.Category) + len(c.Object)
	}
	if size > maxDriftBytes || len(r.res.Drift.Changes) > maxDriftChanges {
		t.Fatalf("%d changes of %d bytes", len(r.res.Drift.Changes), size)
	}
	b, err = json.Marshal(r.res)
	if err != nil || len(b) > 2*maxDriftBytes {
		t.Fatalf("the result is %d bytes (%v)", len(b), err)
	}
}

func TestDeclarativeEmptyLedgerAheadOfTargetRefused(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	for _, s := range createScript(declV1, declV2) {
		d.exec(s)
	}
	r := d.declare(f.input("v1"))
	wantVerdict(t, r, VerdictRefused)
	wantEqual(t, "lineage", *r.res.Lineage, LineageResult{Live: ptr(f.h["v2"]), Match: LineageNone})
	if !strings.Contains(r.err.Error(), "cannot be adopted") || len(r.res.Notes) != 0 {
		t.Fatalf("error %v, notes %+v", r.err, r.res.Notes)
	}
	if d.exists("zentoris.schema_migrations") {
		t.Fatal("a refused adoption created the ledger")
	}
}

func TestDeclarativeEmptyMeansTheOwnedNamespaces(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	d.exec("CREATE SCHEMA unowned")
	d.exec("CREATE TABLE unowned.t (id int)")
	d.exec("CREATE FUNCTION unowned.f() RETURNS int LANGUAGE sql AS 'SELECT 1'")
	r := d.declare(f.input("v2"))
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "lineage", r.res.Lineage.Match, LineageEmpty)
	wantEqual(t, "steps", stepNames(r.res.Steps), []string{"create:v2"})
	d.wantHash(t, f.h["v2"])
	if !d.exists("unowned.t") {
		t.Fatal("the run touched an unowned namespace")
	}

	// An object in an owned namespace is not empty.
	e := newTestDB(t)
	e.exec("CREATE TYPE public.mood AS ENUM ('ok')")
	r = e.declare(f.input("v2"))
	wantVerdict(t, r, VerdictRefused)
	if !strings.Contains(r.err.Error(), "cannot be adopted") {
		t.Fatalf("error = %v", r.err)
	}
}

func TestDeclarativeAsTheDatabaseOwner(t *testing.T) {
	testDatabaseURL(t)
	e := newCatalogEnv(t)
	// The versions are hashed as they are published: loaded by the owner of a database
	// it owns. (On PostgreSQL 14 public belongs to the bootstrap superuser there, so a
	// superuser's own database hashes differently.)
	f := declFixture{h: map[string]CatalogHash{}}
	for ref, steps := range map[string][][]string{"v1": {declV1}, "v2": {declV1, declV2}, "v3": {declV1, declV2, declV3}} {
		scratch, _ := e.ownedDB()
		mustExec(t, scratch, "SET check_function_bodies = off;\n"+strings.Join(createScript(steps...), ";\n"))
		f.h[ref] = mustHash(t, scratch, nil)
	}
	app, _ := e.ownedDB()
	d := &testDB{t: t, db: app}
	in := f.input("v2")
	in.Versions = in.Versions[:3]
	wantVerdict(t, d.declare(in), VerdictApplied)
	in = f.input("v3")
	in.Versions = in.Versions[:3]
	r := d.declare(in)
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "steps", stepNames(r.res.Steps), []string{"v3"})
	if got := mustHash(t, app, nil); got != f.h["v3"] {
		t.Fatalf("hash as the owner = %+v, want %+v", got, f.h["v3"])
	}
}

// stmts makes a stored statement list without time limits of its own.
func stmts(sqls []string) []DeclarativeStatement {
	out := make([]DeclarativeStatement, len(sqls))
	for i, s := range sqls {
		out[i] = DeclarativeStatement{SQL: s}
	}
	return out
}
