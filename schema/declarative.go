package schema

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// DeclarativeVersion is one published version of a declarative schema, as the lineage
// handed to ApplyDeclarative lists it.
type DeclarativeVersion struct {
	// Ref names the version: 1-128 characters of A-Z a-z 0-9 . _ : -, starting with a
	// letter or digit. Refs are unique within one input.
	Ref string `json:"ref"`
	// Parent is the Ref of the version this one's step starts from; empty for the first
	// version of a line. A parent missing from the input ends the walk there.
	Parent string `json:"parent,omitempty"`
	// DeclaredHash identifies the version's declared schema. Two versions with the same
	// declared hash have the same schema.
	DeclaredHash DeclaredHash `json:"declaredHash"`
	// Declared is the version's declared schema, one SQL statement per entry, in an order
	// that creates every object after the objects it depends on. The run replays it on a
	// scratch database to build the version's reference schema, which a step must
	// produce. It is required for the target, for every version whose step the run
	// applies and for the parent of such a step that cannot run in one transaction, and is
	// otherwise optional, but for the recorded version after the server's major changed;
	// nil means not sent (CodeDeclaredMissing names a missing one). It is checked like a txmode
	// none migration file, so its statements' SQL joined may not exceed MaxFileBytes, and it
	// may hold only CREATE, ALTER, COMMENT, GRANT and REVOKE of objects in the owned
	// namespaces (an unqualified name is in public), and only the extensions the package
	// documentation lists, since it is replayed before any step is approved; a
	// materialized view replays WITH NO DATA. An extension PostgreSQL does not mark trusted
	// (vector) replays only for a role allowed to create it, such as a superuser or a
	// managed service's admin role. It replays in one transaction that is rolled back; a
	// function it declares that the server runs while creating an object (a generated
	// column, a partition bound, an added column's default) can still cancel or terminate
	// the sessions of the database owner's role then.
	Declared []string `json:"declared,omitempty"`
	// Step is the stored statement list that takes the parent's schema to this
	// version's, in order, one SQL statement per entry. It is run as stored, never
	// regenerated. It is checked like a migration file, so its statements' SQL joined
	// may not exceed MaxFileBytes.
	Step []DeclarativeStatement `json:"step"`
}

// DeclaredHash identifies a version's declared schema: the identifier of the algorithm
// that computed it and its digest. The run compares declared hashes but never computes
// one.
type DeclaredHash struct {
	// Algorithm is 1-64 characters of a-z 0-9 . _ : -, starting with a letter or digit.
	Algorithm string `json:"algorithm"`
	// Digest is 1-256 characters of A-Z a-z 0-9 + / = . _ : -.
	Digest string `json:"digest"`
}

var (
	declaredAlgorithmPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._:-]{0,63}$`)
	declaredDigestPattern    = regexp.MustCompile(`^[A-Za-z0-9+/=._:-]{1,256}$`)
)

func (h DeclaredHash) valid() bool {
	return declaredAlgorithmPattern.MatchString(h.Algorithm) && declaredDigestPattern.MatchString(h.Digest)
}

// DeclarativeStatement is one stored statement of a declarative step or create script,
// with the time limits it runs under.
type DeclarativeStatement struct {
	// SQL is exactly one SQL statement.
	SQL string `json:"sql"`
	// TimeoutMs bounds how long the statement runs (its statement_timeout), in
	// milliseconds; 0 means no bound but the run's context, as for a statement without
	// one. A statement that runs longer fails its step.
	TimeoutMs int64 `json:"timeoutMs,omitempty"`
	// LockTimeoutMs bounds how long the statement waits for each lock (its
	// lock_timeout), in milliseconds; 0 means the run's own. A statement that waits longer
	// fails as a lock timeout, which the run retries like any other. A concurrent index
	// statement waits under the larger of this and ten minutes instead, and a wait that
	// runs out fails it without another attempt.
	LockTimeoutMs int64 `json:"lockTimeoutMs,omitempty"`
}

// maxTimeoutMs is the largest timeout PostgreSQL accepts, in milliseconds.
const maxTimeoutMs = 1<<31 - 1

// DeclarativeInput is what one declarative run applies, and the rules it follows. Its
// JSON encoding is the shape the package documentation shows.
type DeclarativeInput struct {
	// Target is the Ref of the version to reach.
	Target string `json:"target"`
	// Versions holds the target, its ancestors and every other version the database
	// may be at: descendants of the target (an application rolled back) and versions of
	// other lines (forks), so the run can tell those apart from drift. At most MaxFiles.
	Versions []DeclarativeVersion `json:"versions"`
	// CreateScript takes an empty database to the target's schema, one SQL statement
	// per entry. It runs only on an empty database with an empty ledger. Like a step,
	// at most MaxFileBytes of SQL.
	CreateScript []DeclarativeStatement `json:"createScript"`
	// Namespaces are the namespaces the schema owns; nil means ["public"]. They are
	// what the catalog hash reads (see HashCatalog).
	Namespaces []string `json:"namespaces,omitempty"`
	// Approval is the rule for pending steps; it is required. The create script of an
	// empty database is always approved.
	Approval ApprovalRule `json:"approval"`
	// Approved names steps (version Refs) approved beyond the rule.
	Approved []string `json:"approved,omitempty"`
	// RunID identifies the run in the ledger, as ApplyInput.RunID.
	RunID string `json:"runId,omitempty"`
	// Log receives one line per event, as ApplyInput.Log.
	Log io.Writer `json:"-"`

	hooks *applyHooks
}

// LineageResult reports where a declarative run found the database.
type LineageResult struct {
	// Live is the hash the database had when the run last read it: when it planned, or
	// when it refused a step because of the schema it found.
	Live *CatalogHash `json:"live,omitempty"`
	// Match is one of the Lineage constants.
	Match LineageMatch `json:"match"`
	// Version is the version the database matched, or the one whose step it resumed.
	Version string `json:"version,omitempty"`
	// ForkPoint is, for a diverged database, the last version its line shares with the
	// target's; empty when the lines share none.
	ForkPoint string `json:"forkPoint,omitempty"`
}

// LineageMatch says how the database's hash relates to the target: one of the Lineage
// constants. A later version may add a value.
type LineageMatch string

// Lineage matches.
const (
	// LineageTarget: the database is at the target; nothing runs.
	LineageTarget LineageMatch = "target"
	// LineageAncestor: the database is at an ancestor; the later steps run in order.
	LineageAncestor LineageMatch = "ancestor"
	// LineageDescendant: the database is ahead of the target (an application rolled
	// back); nothing runs and the result notes it.
	LineageDescendant LineageMatch = "descendant"
	// LineageDiverged: the database is at a version of another line; refused.
	LineageDiverged LineageMatch = "diverged"
	// LineageNone: the database matches no version; refused as drift.
	LineageNone LineageMatch = "none"
	// LineageEmpty: an empty database; the create script runs.
	LineageEmpty LineageMatch = "empty"
	// LineageResuming: a step was partly applied; the run finishes it first.
	LineageResuming LineageMatch = "resuming"
)

// Ledger kinds of a declarative schema.
const (
	kindDeclarativeStep    = "declarative-step"
	kindDeclarativeCreate  = "declarative-create"
	kindDeclarativeAdopted = "declarative-adopted"
)

func isDeclarativeKind(kind string) bool { return strings.HasPrefix(kind, "declarative-") }

// ledgerPrefix maps a declarative ledger kind to the prefix of its rows' names.
var ledgerPrefix = map[string]string{
	kindDeclarativeStep:    "step:",
	kindDeclarativeCreate:  "create:",
	kindDeclarativeAdopted: "adopt:",
}

// ledgerName names a declarative ledger row: its kind's prefix, the version and the run
// that started it, so a version applied again after the schema went back (by hand) gets
// a row of its own.
func ledgerName(kind, ref, runID string) string { return ledgerPrefix[kind] + ref + "@" + runID }

// ledgerRef returns the version a declarative ledger row names.
func ledgerRef(kind, name string) string {
	ref, _, _ := strings.Cut(strings.TrimPrefix(name, ledgerPrefix[kind]), "@")
	return ref
}

var refPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

// declarative is the parsed input of a declarative run.
type declarative struct {
	in     DeclarativeInput
	ns     []string
	byRef  map[string]*declVersion
	target *declVersion
	// chain is the target's line, oldest first, as far back as the input reaches.
	chain  []*declVersion
	create parsedStep
	// refs holds the reference schemas built so far, by declared hash and declared text.
	refs map[refKey]*catalog
}

type declVersion struct {
	DeclarativeVersion
	// onChain is the version's index in chain, or -1.
	onChain int
	step    parsedStep
	// declared is the declared schema, parsed; nil when the input has none.
	declared []Statement
	// ref is the reference schema built from declared, once built.
	ref *catalog
}

// parsedStep is a stored statement list, checked and split like a migration file.
type parsedStep struct {
	stmts         []Statement
	checksum      string
	transactional bool
	destructive   bool
}

// ApplyDeclarative brings the database to the target version of a declarative schema
// by running stored steps; it never computes a difference between schemas. It returns
// the run's Result; the error is nil unless the verdict is refused or failed.
//
// The run works like Apply - one session advisory lock, a fresh session per unit, the
// ledger zentoris.schema_migrations, lock_timeout and bounded retries, the approval rule,
// errors filtered so they never carry server text - and decides what to run from the
// canonical catalog hash L of the owned namespaces (HashCatalog) and the schema the
// ledger recorded (zentoris.schema_catalog: a version and its hash on this database):
//
//   - L is not the recorded hash: drift, refused; the result lists the difference
//     between the recorded schema and the database (Result.Drift), computed over the
//     rows the hash reads.
//   - The recorded version is the target, or has the target's declared hash: nothing
//     runs.
//   - It is an ancestor, or has an ancestor's declared hash: the steps after it run in
//     order (after the latest such ancestor).
//   - It is a descendant: nothing runs; the result notes that the schema is ahead.
//   - It is a version of another line: refused, naming where the lines fork.
//   - The lineage does not list it: refused.
//
// A schema the ledger recorded on another PostgreSQL major (the server was upgraded) is
// compared with the recorded version's reference schema, built on this server: with its
// hash the database is recorded again at that version and the run goes on, anything else
// is refused with the difference. A database holding objects whose ledger records no
// schema is compared with the target's reference schema: when L is its hash
// the target is recorded (an adoption, when the ledger is empty); anything else is
// refused, with the difference from the reference. An empty database runs the create
// script; empty means the owned namespaces hold no relation, routine or type (an
// extension's members aside), no owned namespace other than public exists and the
// ledger is empty - objects in other namespaces do not count. Before each step the run
// checks that the database still has the hash recorded for the step's parent; a database
// that moved is refused with the difference.
//
// Every step is verified against its version's reference schema: before the first
// statement of a run touches the database, the run replays the declared schema
// (DeclarativeVersion.Declared) of each version whose step it applies, statement by
// statement in one transaction it rolls back, on a scratch database of the same server,
// created from template0 with the database's encoding, locale and owner and its defaults
// for every role and the run's role (ALTER DATABASE and ALTER ROLE ... IN DATABASE ...
// SET), named by a fixed prefix and the database's OID, and reads its hash, each
// statement under the run's lock_timeout and a statement_timeout of a minute; the scratch
// database is dropped again, and any an earlier run left (a name of exactly that pattern
// owned by the database's owner) is removed when the next run starts; one of the pattern
// another role owns is kept, and the run logs its name. A reference is built once per
// declared text, and not at all when nothing is pending. The run's role needs CREATEDB
// and membership in the database's owner for it; without them the run is refused with
// CodeNoCreateDB or CodeNotOwnerMember, a run the scratch database does not admit with
// CodeScratchNoConnect or CodeScratchRejected, and a declared schema that fails on the
// scratch database with CodeDeclaredFailed, all before anything was applied. Before a
// step that cannot run in one transaction, the reference of its parent must have the
// database's hash too; otherwise the server's setup, not the step, would make the step
// mismatch where it cannot be rolled back, and the run is refused with CodeSetupMismatch
// before the step starts.
//
// A step is recorded only when the schema has its reference's hash, read inside the
// transaction that records it, and the ledger then records that hash and the rows it was
// computed from, the baseline the next run's parent check and drift difference use, and
// Result.Recorded reports it. A step whose statements cannot all run in one transaction
// (CREATE INDEX CONCURRENTLY, ALTER TYPE ... ADD VALUE, ...) runs like a txmode none
// file, records the schema each part left, and resumes by position, without
// regenerating anything, only when the database still has that schema; otherwise the run
// is refused with the difference (DriftResult.Step). A step whose statements all ran
// without producing its reference's hash is refused with CodeStepMismatch: a
// transactional one is rolled back; any other stays partly applied and the ledger
// records that, so every later run refuses it the same way, with the live hash and the
// difference from the schema before the step, until the owned namespaces have the
// version's schema (the step is then recorded) or the schema before the step (the step
// then runs again from its start). Both refusals show in Result.Mismatch which rows
// differ from the reference schema.
//
// Before anything else, a global default privilege of the role the run's sessions start
// as (ALTER DEFAULT PRIVILEGES without IN SCHEMA) refuses the run: every object a step
// created would get privileges the declared schema does not have. Each refusal's Fix is
// the statement that removes it. Default privileges of other roles are not checked, and
// those set IN SCHEMA for an owned namespace are part of the hash.
//
// Every migration session, and every replay of a declared schema, runs with
// search_path public, TimeZone UTC, DateStyle 'ISO, MDY' and check_function_bodies off
// (pinnedSettings), whatever the database's or role's defaults, so a statement resolves
// names and reads constants the same way on both, and a function body may name an object
// a later statement creates. A grant to a role the database does not have fails its
// step, and the replay of a declared schema holding one.
func ApplyDeclarative(ctx context.Context, db *sql.DB, in DeclarativeInput) (Result, error) {
	start := time.Now()
	r := &runner{in: ApplyInput{Approval: in.Approval, Approved: in.Approved, RunID: in.RunID, Log: in.Log, hooks: in.hooks},
		res: Result{
			Format: ResultFormat, Steps: []StepResult{}, Pending: []PendingStep{},
			Notes: []Finding{}, Errors: []RunError{},
		}, expect: map[string]bool{}, kind: kindDeclarativeStep, decl: &declarative{in: in}}
	r.settings()
	r.run(ctx, db)
	r.res.DurationMs = time.Since(start).Milliseconds()
	if len(r.res.Errors) > 0 {
		return r.res, r.res.Errors[0]
	}
	return r.res, nil
}

// validateDeclarative checks the input before connecting.
func (r *runner) validateDeclarative() bool {
	d, in := r.decl, &r.decl.in
	errs, ok := r.validateRun()
	if !ok {
		return false
	}
	ns, err := ownedNamespaces(in.Namespaces)
	if err != nil {
		errs = append(errs, RunError{Message: strings.TrimPrefix(err.Error(), "schema: ")})
	}
	d.ns = ns
	if len(in.Versions) > MaxFiles {
		errs = append(errs, RunError{Message: fmt.Sprintf("the lineage has %d versions; the limit is %d", len(in.Versions), MaxFiles)})
		r.refuse(errs...)
		return false
	}
	total, declaredTotal := stepBytes(in.CreateScript), 0
	for _, v := range in.Versions {
		n := stepBytes(v.Step)
		total += n
		if n > MaxFileBytes {
			errs = append(errs, RunError{File: v.Ref, Message: fmt.Sprintf("the step is %d bytes; the limit is %d", n, MaxFileBytes)})
		}
		declaredTotal += declaredBytes(v.Declared)
	}
	if total > MaxTotalBytes {
		errs = append(errs, RunError{Message: fmt.Sprintf("the lineage's steps and create script total %d bytes; the limit is %d", total, MaxTotalBytes)})
	}
	if declaredTotal > MaxTotalBytes {
		errs = append(errs, RunError{Message: fmt.Sprintf("the lineage's declared schemas total %d bytes; the limit is %d", declaredTotal, MaxTotalBytes)})
	}
	if len(errs) > 0 {
		r.refuse(errs...)
		return false
	}
	d.byRef = map[string]*declVersion{}
	d.refs = map[refKey]*catalog{}
	badRefs, badHashes := 0, 0
	for _, v := range in.Versions {
		if !refPattern.MatchString(v.Ref) || (v.Parent != "" && !refPattern.MatchString(v.Parent)) {
			badRefs++
			continue
		}
		if !v.DeclaredHash.valid() {
			badHashes++
		}
		if d.byRef[v.Ref] != nil {
			errs = append(errs, RunError{Message: fmt.Sprintf("the lineage lists version %s twice", v.Ref)})
			continue
		}
		d.byRef[v.Ref] = &declVersion{DeclarativeVersion: v, onChain: -1}
	}
	if badRefs > 0 {
		errs = append(errs, RunError{Message: fmt.Sprintf("%d version refs are not valid: a ref is 1-128 characters of A-Z a-z 0-9 . _ : -, starting with a letter or digit", badRefs)})
	}
	if badHashes > 0 {
		errs = append(errs, RunError{Message: fmt.Sprintf("%d declared hashes are not valid: an algorithm is 1-64 characters of a-z 0-9 . _ : -, a digest 1-256 characters of A-Z a-z 0-9 + / = . _ : -", badHashes)})
	}
	d.target = d.byRef[in.Target]
	if d.target == nil {
		errs = append(errs, RunError{Message: "the target must be a version of the lineage"})
	}
	if len(errs) > 0 {
		r.refuse(errs...)
		return false
	}
	// Every walk along parents must end within the number of versions.
	for _, v := range d.byRef {
		n := 0
		for p := v; p != nil; p = d.byRef[p.Parent] {
			if n++; n > len(d.byRef) {
				r.refuse(RunError{Message: fmt.Sprintf("the lineage's parents form a cycle through version %s", v.Ref)})
				return false
			}
		}
	}
	for p := d.target; p != nil; p = d.byRef[p.Parent] {
		d.chain = append([]*declVersion{p}, d.chain...)
	}
	for i, v := range d.chain {
		v.onChain = i
		step, msg := parseStep(v.Step)
		if msg != "" {
			errs = append(errs, RunError{File: v.Ref, Message: "the step is refused: " + msg})
		}
		v.step = step
	}
	for _, ref := range sortedRefs(d.byRef) {
		v := d.byRef[ref]
		if v.Declared == nil {
			continue
		}
		declared, msg := parseDeclared(v.Declared, newDeclaredScope(d.ns))
		if msg != "" {
			errs = append(errs, RunError{File: declaredName(v.Ref), Message: "the declared schema is refused: " + msg})
		}
		v.declared = declared
	}
	if d.target.Declared == nil {
		errs = append(errs, RunError{File: declaredName(d.target.Ref), Code: CodeDeclaredMissing, Message: "the target's declared schema is missing; the run verifies every step against it"})
	}
	create, msg := parseStep(in.CreateScript)
	if msg != "" {
		errs = append(errs, RunError{File: "create:" + d.target.Ref, Message: "the create script is refused: " + msg})
	}
	d.create = create
	if len(errs) > 0 {
		r.refuse(errs...)
		return false
	}
	return true
}

// sortedRefs returns the refs of byRef in byte-wise order, so errors come in a stable order.
func sortedRefs(byRef map[string]*declVersion) []string {
	refs := make([]string, 0, len(byRef))
	for ref := range byRef {
		refs = append(refs, ref)
	}
	slices.Sort(refs)
	return refs
}

// refKey identifies a reference schema: a declared hash and the digest of the declared
// statements, so two versions share one only when they declare the same text.
type refKey struct {
	hash    DeclaredHash
	content string
}

func (v *declVersion) refKey() refKey {
	return refKey{v.DeclaredHash, statementsDigest(v.declared)}
}

// declaredName names a version's declared schema in an error.
func declaredName(ref string) string { return "declared:" + ref }

// declaredBytes is the size of a declared schema as parseDeclared joins it.
func declaredBytes(stmts []string) int {
	n := 0
	for _, s := range stmts {
		n += len(s) + len("\n;\n")
	}
	return n
}

// parseDeclared checks a declared schema as a txmode none file and admits only object DDL in scope.
func parseDeclared(stmts []string, scope declaredScope) ([]Statement, string) {
	for i, s := range stmts {
		got, err := Split(s)
		if err != nil || len(got) != 1 {
			return nil, fmt.Sprintf("statement %d must hold exactly one SQL statement", i+1)
		}
	}
	var b strings.Builder
	b.WriteString("-- zentoris:txmode none\n;\n")
	for _, s := range stmts {
		b.WriteString(s)
		b.WriteString("\n;\n")
	}
	rep, parsed := analyzeFile("declared.sql", []byte(b.String()))
	if rep.Refused {
		f := rep.Refusals[0]
		if f.Statement > 0 {
			return nil, fmt.Sprintf("statement %d: %s", f.Statement, f.Message)
		}
		return nil, f.Message
	}
	if len(parsed) != len(stmts) {
		return nil, "every entry must hold exactly one SQL statement"
	}
	for i, st := range parsed {
		if msg := declaredRefusal(st.tokens, scope); msg != "" {
			return nil, fmt.Sprintf("statement %d: %s; a declared schema holds only CREATE, ALTER, COMMENT, GRANT and REVOKE of objects in the owned namespaces", i+1, msg)
		}
		w := words(st.tokens)
		if w.up(0) == "CREATE" && w.seq(1, "MATERIALIZED", "VIEW") {
			parsed[i].SQL = withNoData(st)
		}
		switch {
		case !st.RunsAlone || addedEnumLabel(st.tokens) != nil:
		case w.up(0) == "CREATE" && w.seq(w.skip(1, "UNIQUE"), "INDEX", "CONCURRENTLY"):
			// The replay runs in one transaction; an index built at once is the same index.
			c := st.tokens[w.skip(1, "UNIQUE")+1]
			off := st.tokens[0].start
			parsed[i].SQL = st.SQL[:c.start-off] + st.SQL[c.end-off:]
		default:
			return nil, fmt.Sprintf("statement %d: %s cannot run in a transaction; a declared schema replays in one", i+1, nonTransactional(st.tokens))
		}
	}
	return parsed, ""
}

// stepBytes is the size of a stored statement list as parseStep joins it.
func stepBytes(stmts []DeclarativeStatement) int {
	n := 0
	for _, s := range stmts {
		n += len(s.SQL) + len("\n;\n")
	}
	return n
}

// parseStep checks a stored statement list as one migration file: one statement per
// entry, every per-file refusal applied, and run statement by statement (txmode none)
// when one of its statements cannot run in a transaction. It returns why it is refused,
// or "". Each statement keeps its own time limits; they are not part of the step's
// checksum or statement digest, so a step resumes by position whatever its limits.
func parseStep(stmts []DeclarativeStatement) (parsedStep, string) {
	nonTx := false
	for i, s := range stmts {
		if s.TimeoutMs < 0 || s.TimeoutMs > maxTimeoutMs || s.LockTimeoutMs < 0 || s.LockTimeoutMs > maxTimeoutMs {
			return parsedStep{}, fmt.Sprintf("statement %d: a timeout must be 0 to %d milliseconds", i+1, maxTimeoutMs)
		}
		got, err := Split(s.SQL)
		if err != nil || len(got) != 1 {
			return parsedStep{}, fmt.Sprintf("statement %d must hold exactly one SQL statement", i+1)
		}
		nonTx = nonTx || got[0].RunsAlone
	}
	// The header is always explicit, so a comment that starts the first entry is never
	// read as a directive of the step.
	var b strings.Builder
	if nonTx {
		b.WriteString("-- zentoris:txmode none\n")
	}
	b.WriteString(";\n")
	for _, s := range stmts {
		b.WriteString(s.SQL)
		b.WriteString("\n;\n")
	}
	rep, parsed := analyzeFile("step.sql", []byte(b.String()))
	if rep.Refused {
		f := rep.Refusals[0]
		if f.Statement > 0 {
			return parsedStep{}, fmt.Sprintf("statement %d: %s", f.Statement, f.Message)
		}
		return parsedStep{}, f.Message
	}
	if len(parsed) != len(stmts) {
		return parsedStep{}, "every entry must hold exactly one SQL statement"
	}
	for i, s := range stmts {
		parsed[i].timeoutMs, parsed[i].lockTimeoutMs = s.TimeoutMs, s.LockTimeoutMs
	}
	return parsedStep{stmts: parsed, checksum: statementsDigest(parsed), transactional: !nonTx, destructive: rep.Destructive}, ""
}

// declPending is a step a declarative run has to apply.
type declPending struct {
	pendingStep
	display string
	kind    string
	version *declVersion
	// parent is the hash the database must have before the step starts, and parentRef
	// its version; parent is nil when the step resumes or is the create script.
	parent    *CatalogHash
	parentRef string
}

// verifiesParent reports whether p's parent's reference must match the database before
// p starts: p cannot be rolled back, so a server-setup difference is caught first.
func (p declPending) verifiesParent() bool {
	return p.kind == kindDeclarativeStep && !p.resumed && !p.mig.Transactional
}

// declPlan is what the planning unit read.
type declPlan struct {
	led ledger
	// versioned is set when the ledger holds a versioned migration; nothing else is read.
	versioned bool
	base      *baselineRecord
	baseTable bool
	fixes     []RunError
	empty     bool
	running   *ledgerRow
	live      *catalog
}

// resumeAction is what a run does with a partly applied step.
type resumeAction int

const (
	resumeRefused resumeAction = iota // refused; the run ends
	resumeGoOn                        // run the rest of its statements
	resumeSettle                      // the schema is the version's: record the step
	resumeRestart                     // the schema is the parent's: run it from the start
)

// resetRunning starts a partly applied step over: no statement done, its stored checksum.
const resetRunning = `UPDATE zentoris.schema_migrations SET statements_done = 0, statements_digest = $2, checksum = $3,
	invalid_indexes_before = NULL, cleanup_target = NULL, run_id = $4
WHERE name = $1 AND status = 'running'`

// declarativeSession plans the run in a session of its own, then applies the pending
// steps.
func (r *runner) declarativeSession(ctx context.Context) {
	d := r.decl
	var pl declPlan
	if err := r.unit(ctx, true, func() error {
		if err := r.warnSuperuser(ctx); err != nil {
			return err
		}
		if err := r.sweepScratch(ctx); err != nil {
			return err
		}
		var err error
		if pl.led, err = readLedger(ctx, r); err != nil {
			return err
		}
		for i, row := range pl.led.rows {
			if !isDeclarativeKind(row.kind) {
				pl.versioned = true
				return nil
			}
			if row.status == statusRunning {
				pl.running = &pl.led.rows[i]
			}
		}
		if pl.fixes, err = r.globalDefaultPrivileges(ctx); err != nil {
			return err
		}
		if pl.base, pl.baseTable, err = r.readBaseline(ctx); err != nil {
			return err
		}
		if len(pl.led.rows) == 0 {
			if pl.empty, err = r.ownedEmpty(ctx); err != nil {
				return err
			}
		}
		pl.live, err = r.readLiveCatalog(ctx, "the catalog read of the plan")
		return err
	}); err != nil {
		r.readFailed(err)
		return
	}
	if pl.versioned {
		r.refuse(RunError{Message: "the ledger holds versioned migrations; a declarative schema cannot take this database over"})
		return
	}
	if len(pl.fixes) > 0 {
		r.refuse(pl.fixes...)
		return
	}
	live := pl.live.hash()
	lin := &LineageResult{Live: &live}
	r.res.Lineage = lin
	rerecord := false
	if stale := pl.base; stale != nil && stale.hash.ServerMajor != live.ServerMajor {
		pl.base = nil
		v := d.byRef[stale.version]
		if v == nil || pl.running != nil {
			r.logf("the schema the ledger recorded was read on PostgreSQL %d and the database runs PostgreSQL %d; it is ignored",
				stale.hash.ServerMajor, live.ServerMajor)
		} else {
			// A hash compares only within one major: the recorded version's reference is rebuilt on this one.
			r.logf("the schema the ledger recorded, version %s's, was read on PostgreSQL %d and the database runs PostgreSQL %d; its reference schema is built again",
				v.Ref, stale.hash.ServerMajor, live.ServerMajor)
			if !r.references(ctx, []*declVersion{v}) {
				return
			}
			if v.ref.hash() != live {
				lin.Match = LineageNone
				r.res.Drift = driftResult(v.Ref, v.ref, pl.live)
				r.refuse(RunError{Message: fmt.Sprintf("the ledger recorded version %s on PostgreSQL %d, and on PostgreSQL %d the database does not have the hash of that version's reference schema (see drift: how the database differs from it); bring the owned namespaces to version %s's schema",
					v.Ref, stale.hash.ServerMajor, live.ServerMajor, v.Ref)})
				return
			}
			pl.base = &baselineRecord{version: v.Ref, hash: live, cat: pl.live}
			rerecord = true
		}
	}
	for _, row := range pl.led.rows {
		r.expect[row.name] = true
	}
	if h := r.in.hooks; h != nil && h.afterPlan != nil {
		h.afterPlan()
	}

	var pending []declPending
	var adopt *declVersion
	var resume *declPending
	action := resumeGoOn
	switch {
	case pl.running != nil:
		p, ok := r.resumePlan(pl.running)
		if !ok {
			return
		}
		if p.leftover != nil {
			// What the interrupted statement left would read as a change of the schema.
			if err := r.cleanup(ctx, p.mig.Name, p.done, *p.leftover); err != nil {
				r.fail(filterError(err, p.display, 0))
				return
			}
			p.leftover = nil
			if !r.reread(ctx, &pl) {
				return
			}
		}
		resume = &p
		if !r.references(ctx, []*declVersion{p.version}) {
			return
		}
		if action = r.resumeCheck(p, pl.base, pl.live); action == resumeRefused {
			return
		}
		pending = r.stepsAfter(p.version)
		if action != resumeSettle {
			pending = append([]declPending{p}, pending...)
		}
	case pl.empty:
		lin.Match = LineageEmpty
		r.res.EmptyDatabase = true
		r.logf("empty database: the create script of %s runs", d.target.Ref)
		pending = []declPending{{
			pendingStep: pendingStep{mig: migration{Name: ledgerName(kindDeclarativeCreate, d.target.Ref, r.in.RunID), Checksum: d.create.checksum,
				Transactional: d.create.transactional, Statements: d.create.stmts}, destructive: d.create.destructive},
			display: "create:" + d.target.Ref, kind: kindDeclarativeCreate, version: d.target,
		}}
	case pl.base == nil || pl.base.version == "":
		// No schema recorded: only the target's own reference schema identifies it.
		if !r.references(ctx, []*declVersion{d.target}) {
			return
		}
		if d.target.ref.hash() != live {
			lin.Match = LineageNone
			msg := "the database holds objects in its owned namespaces, the ledger records no schema of the lineage and the schema is not the target's, so it cannot be adopted; bring the owned namespaces to the target's schema first"
			if len(pl.led.rows) > 0 {
				msg = "the ledger records no schema to compare the database with, and the schema is not the target's; bring the owned namespaces to the target's schema"
			}
			r.refuseAdoption(msg, pl.live)
			return
		}
		lin.Match, lin.Version = LineageTarget, d.target.Ref
		adopt = d.target
	case pl.base.hash != live:
		lin.Match = LineageNone
		r.refuseDrift(pl.base, pl.live)
		return
	default:
		m, v, fork := d.locate(pl.base.version)
		lin.Match = m
		if v != nil {
			lin.Version = v.Ref
		}
		if fork != nil {
			lin.ForkPoint = fork.Ref
		}
		firstAdoption := len(pl.led.rows) == 0
		switch m {
		case LineageTarget, LineageAncestor:
			if firstAdoption {
				adopt = v
			}
			pending = r.stepsAfter(v)
		case LineageDescendant:
			if firstAdoption {
				r.refuse(RunError{Message: fmt.Sprintf("the database's schema is version %s's, which follows the target %s, and the ledger is empty: a database is adopted only at the target or one of its ancestors; run with %s or a later version as the target",
					v.Ref, d.target.Ref, v.Ref)})
				return
			}
			r.res.Notes = append(r.res.Notes, Finding{Rule: noteSchemaAhead,
				Message: fmt.Sprintf("the schema is ahead of the target: the database is at version %s, which follows %s; nothing was applied", v.Ref, d.target.Ref)})
			r.res.Recorded = append(r.res.Recorded, RecordedVersion{Version: v.Ref, CatalogHash: live})
			r.res.Verdict = VerdictUpToDate
			r.logf("schema is ahead: the database is at %s; nothing to apply", v.Ref)
			return
		case LineageDiverged:
			msg := fmt.Sprintf("the database is at version %s, on another line than the target %s", v.Ref, d.target.Ref)
			if fork != nil {
				msg += fmt.Sprintf("; the lines fork after version %s", fork.Ref)
			} else {
				msg += "; the lines share no version"
			}
			r.refuse(RunError{Message: msg + "; a run never crosses from one line to another"})
			return
		default:
			r.refuse(RunError{Message: fmt.Sprintf("the ledger records the schema of version %s, which the lineage does not list; run with a lineage that does", pl.base.version)})
			return
		}
	}

	for _, p := range pending {
		approved := p.kind == kindDeclarativeCreate || r.approves(p.version.Ref, p.destructive)
		r.res.Pending = append(r.res.Pending, PendingStep{Name: p.display, Destructive: p.destructive, Approved: approved})
		if !approved {
			r.res.Verdict = VerdictNeedsApproval
			r.logf("needs approval: %s is not approved; nothing was applied", p.display)
		}
	}
	if r.res.Verdict == VerdictNeedsApproval {
		return
	}
	// Every reference is built before the first statement touches the database.
	versions := make([]*declVersion, len(pending))
	for i, p := range pending {
		versions[i] = p.version
	}
	for _, p := range pending {
		if p.verifiesParent() {
			versions = append(versions, d.byRef[p.parentRef])
		}
	}
	if !r.references(ctx, versions) {
		return
	}
	parent := live
	for i := range pending {
		if p := &pending[i]; p.kind == kindDeclarativeStep && !p.resumed {
			h := parent
			p.parent = &h
		}
		parent = pending[i].version.ref.hash()
	}
	for _, p := range pending {
		if pv := d.byRef[p.parentRef]; p.verifiesParent() && pv.ref.hash() != *p.parent {
			r.res.Mismatch = driftResult(pv.Ref, pv.ref, pl.live)
			r.refuse(RunError{File: p.display, Code: CodeSetupMismatch, Message: fmt.Sprintf(
				"step %s cannot run in one transaction, so it starts only when the database has the hash of its parent %s's reference schema, and it does not: the server's setup makes the scratch database differ from this one (see mismatch: how the database differs from the reference schema), so the step would not produce its reference either; nothing was applied",
				p.display, pv.Ref)})
			return
		}
	}

	if !pl.led.exists || !pl.baseTable || adopt != nil || pl.empty || rerecord {
		var adoptRow *ledgerRow
		if adopt != nil && len(pl.led.rows) == 0 {
			adoptRow = &ledgerRow{name: ledgerName(kindDeclarativeAdopted, adopt.Ref, r.in.RunID), checksum: live.Digest, kind: kindDeclarativeAdopted}
		}
		var base *catalog
		baseRef := ""
		switch {
		case adopt != nil:
			base, baseRef = pl.live, adopt.Ref
		case pl.empty:
			base = pl.live // the empty database, which a create script that stops is compared with
		case rerecord:
			base, baseRef = pl.live, pl.base.version
		}
		if err := r.retry(ctx, "", true, func() (int, error) {
			return 0, r.initDeclarativeLedger(ctx, pl.led.exists, pl.baseTable, pl.empty, adoptRow, baseRef, base)
		}); err != nil {
			return
		}
		if adoptRow != nil {
			r.res.Adopted = &AdoptionResult{Tool: "hash", Version: adopt.Ref, Files: 1}
			r.logf("adopted the database at version %s by its hash", adopt.Ref)
		}
	}

	switch action {
	case resumeSettle:
		if !r.settleStep(ctx, *resume, pl.running.done) {
			return
		}
	case resumeRestart:
		if !r.restartStep(ctx, &pending[0], pl.running.done) {
			return
		}
	}
	if len(pending) == 0 {
		r.res.Verdict = cmp.Or(r.res.Verdict, VerdictUpToDate)
		if r.res.Verdict == VerdictUpToDate {
			r.res.Recorded = append(r.res.Recorded, RecordedVersion{Version: d.target.Ref, CatalogHash: live})
			r.logf("up to date: the database is at %s", d.target.Ref)
		}
		return
	}
	for i, p := range pending {
		r.retries = 0 // the catalog read before the step counts as the step's
		if p.parent != nil && !r.checkParent(ctx, p) {
			r.res.Pending = r.res.Pending[i:]
			return
		}
		step := StepResult{Name: p.display, Checksum: p.mig.Checksum, Transactional: p.mig.Transactional,
			Destructive: p.destructive, Statements: len(p.mig.Statements), ResumedFrom: p.done}
		begin := time.Now()
		r.kind = p.kind
		v := p.version
		r.afterStep = func(ctx context.Context, m migration) error { return r.recordVersion(ctx, v) }
		if !p.mig.Transactional {
			r.afterProgress = func(ctx context.Context, m migration, done int) error { return r.recordProgress(ctx, m.Name, done) }
		}
		var err error
		if p.mig.Transactional {
			err = r.applyTransactional(ctx, p.mig, false)
		} else {
			err = r.applyStepwise(ctx, p.pendingStep, false)
		}
		r.afterStep, r.afterProgress = nil, nil
		var mismatch *hashMismatch
		if errors.As(err, &mismatch) {
			r.stepMismatch(ctx, p, mismatch.cat)
		}
		r.renameFile(p.mig.Name, p.display)
		step.DurationMs = time.Since(begin).Milliseconds()
		step.Retries = r.retries
		r.file, r.stmt = "", 0
		if err != nil {
			r.res.Pending = r.res.Pending[i:]
			return
		}
		r.res.Steps = append(r.res.Steps, step)
		r.res.Recorded = append(r.res.Recorded, RecordedVersion{Version: v.Ref, CatalogHash: v.ref.hash()})
		r.logf("applied %s: %d statements in %dms", step.Name, step.Statements, step.DurationMs)
	}
	r.res.Pending = []PendingStep{}
	r.res.Verdict = VerdictApplied
}

// readFailed ends the run after a unit that only reads failed.
func (r *runner) readFailed(err error) {
	switch {
	case errors.Is(err, ErrOtherServer):
		r.refuse(filterError(err, "", 0))
	case errors.Is(err, ErrUnsupportedServer):
		r.refuse(RunError{Message: strings.TrimPrefix(ErrUnsupportedServer.Error(), "schema: ") + "; this server is another major"})
	default:
		r.fail(filterError(err, "", 0))
	}
}

// reread reads the recorded and the live schema again, in a session of its own.
func (r *runner) reread(ctx context.Context, pl *declPlan) bool {
	if err := r.unit(ctx, true, func() error {
		var err error
		if pl.base, _, err = r.readBaseline(ctx); err != nil {
			return err
		}
		pl.live, err = r.readLiveCatalog(ctx, "the catalog read after the cleanup")
		return err
	}); err != nil {
		r.readFailed(err)
		return false
	}
	live := pl.live.hash()
	r.res.Lineage.Live = &live
	return true
}

// renameFile reports errors and notes of a step by its display name, the name its
// StepResult and PendingStep carry, instead of its ledger row's name.
func (r *runner) renameFile(ledgerName, display string) {
	for i := range r.res.Errors {
		if r.res.Errors[i].File == ledgerName {
			r.res.Errors[i].File = display
		}
	}
	for i := range r.res.Notes {
		if r.res.Notes[i].File == ledgerName {
			r.res.Notes[i].File = display
		}
	}
}

// locate places the recorded version by declared hash: target, latest ancestor, descendant, then fork.
func (d *declarative) locate(ref string) (LineageMatch, *declVersion, *declVersion) {
	v := d.byRef[ref]
	if v == nil {
		return LineageNone, nil, nil
	}
	if v.DeclaredHash == d.target.DeclaredHash {
		return LineageTarget, d.target, nil
	}
	for i := len(d.chain) - 2; i >= 0; i-- {
		if d.chain[i].DeclaredHash == v.DeclaredHash {
			return LineageAncestor, d.chain[i], nil
		}
	}
	for p := d.byRef[v.Parent]; p != nil; p = d.byRef[p.Parent] {
		if p == d.target {
			return LineageDescendant, v, nil
		}
	}
	for p := d.byRef[v.Parent]; p != nil; p = d.byRef[p.Parent] {
		if p.onChain >= 0 {
			return LineageDiverged, v, p
		}
	}
	return LineageDiverged, v, nil
}

// sameSchema reports whether versions a and b ("" for the empty database) have one schema.
func (d *declarative) sameSchema(a, b string) bool {
	va, vb := d.byRef[a], d.byRef[b]
	return a == b || va != nil && vb != nil && va.DeclaredHash == vb.DeclaredHash
}

// stepsAfter returns the steps of the target's line after version v (on the line).
func (r *runner) stepsAfter(v *declVersion) []declPending {
	var out []declPending
	chain := r.decl.chain
	for i := v.onChain + 1; i < len(chain); i++ {
		w := chain[i]
		out = append(out, declPending{
			pendingStep: pendingStep{mig: migration{Name: ledgerName(kindDeclarativeStep, w.Ref, r.in.RunID), Checksum: w.step.checksum,
				Transactional: w.step.transactional, Statements: w.step.stmts}, destructive: w.step.destructive},
			display: w.Ref, kind: kindDeclarativeStep, version: w, parentRef: chain[i-1].Ref,
		})
	}
	return out
}

// resumePlan plans finishing the partly applied step of row: a step of the target's
// line, or the target's create script. Its statements already run must be unchanged.
func (r *runner) resumePlan(row *ledgerRow) (declPending, bool) {
	d := r.decl
	ref := ledgerRef(row.kind, row.name)
	r.res.Lineage.Match, r.res.Lineage.Version = LineageResuming, ref
	v := d.byRef[ref]
	var step parsedStep
	display := ref
	switch {
	case row.kind == kindDeclarativeCreate && v == d.target:
		step, display = d.create, "create:"+ref
		r.res.EmptyDatabase = true
	case row.kind == kindDeclarativeCreate:
		r.refuse(RunError{File: "create:" + ref, Message: "the create script of this version is partly applied; finish it with that version as the target"})
		return declPending{}, false
	case v == nil || v.onChain < 1:
		r.refuse(RunError{File: ref, Message: "the step of this version is partly applied and is not on the way to the target; finish it with that version as the target"})
		return declPending{}, false
	default:
		step = v.step
	}
	if step.transactional || row.done > len(step.stmts) || statementsDigest(step.stmts[:row.done]) != row.digest {
		r.refuse(RunError{File: display, Message: "the statements already applied of this partly applied step differ from the stored step; a stored step must never change"})
		return declPending{}, false
	}
	p := declPending{
		pendingStep: pendingStep{mig: migration{Name: row.name, Checksum: step.checksum, Transactional: false, Statements: step.stmts},
			destructive: step.destructive, resumed: true, done: row.done, leftover: row.leftover, newChecksum: row.checksum != step.checksum},
		display: display, kind: row.kind, version: v,
	}
	if row.kind == kindDeclarativeStep {
		p.parentRef = d.chain[v.onChain-1].Ref
	}
	return p, true
}

// resumeCheck decides, before a partly applied step goes on, from the schema it finds:
// the schema the step left goes on (whatever other version shares its hash); otherwise
// the version's schema records the step; the schema left by a step whose statements all
// ran without producing its hash refuses as that run did; its parent's schema starts it
// over (the way back from such a step); anything else is a change made while the step
// was partly applied, refused with the difference.
func (r *runner) resumeCheck(p declPending, base *baselineRecord, live *catalog) resumeAction {
	n := len(p.mig.Statements)
	lh := live.hash()
	var parent *CatalogHash
	if base != nil && r.decl.sameSchema(base.version, p.parentRef) {
		parent = &base.hash
	}
	var prog *stepProgress
	if base != nil && base.step != nil && base.step.name == p.mig.Name && base.step.done == p.done {
		prog = base.step
	}
	switch {
	case prog != nil && !prog.mismatch && lh == prog.hash:
		return resumeGoOn
	case lh == p.version.ref.hash():
		return resumeSettle
	case prog != nil && prog.mismatch && lh == prog.hash:
		r.refuseMismatch(p, p.done, live, base, live)
		return resumeRefused
	case parent != nil && lh == *parent:
		return resumeRestart
	case prog == nil:
		r.refuse(RunError{File: p.display, Message: fmt.Sprintf(
			"the step is partly applied at statement %d of %d and the ledger holds no record of the schema it left, so the run cannot tell what else changed; bring the owned namespaces to version %s's schema, which records the step, or to the schema before the step, which runs it again from its start",
			p.done, n, p.version.Ref)})
		return resumeRefused
	}
	r.res.Drift = driftResult(base.version, prog.cat, live)
	r.res.Drift.Step, r.res.Drift.StatementsDone = p.display, p.done
	r.refuse(RunError{File: p.display, Message: fmt.Sprintf(
		"the schema changed while the step was partly applied at statement %d of %d, so no more of its statements ran (see drift: how the schema differs from the one the step left); undo those changes and run again, or bring the owned namespaces to version %s's schema, which records the step",
		p.done, n, p.version.Ref)})
	return resumeRefused
}

// settleStep records a partly applied step whose version's schema the database already
// has (done is the statements its ledger row counts).
func (r *runner) settleStep(ctx context.Context, p declPending, done int) bool {
	begin := time.Now()
	r.kind = p.kind
	err := r.retry(ctx, p.mig.Name, true, func() (int, error) {
		return 0, r.inTx(ctx, func() error {
			if err := r.guard(ctx, p.mig.Name, statusRunning, done); err != nil {
				return err
			}
			if err := r.ledgerWrite(ctx, p.mig.Name, setApplied, p.mig.Name, r.in.RunID); err != nil {
				return err
			}
			return r.recordVersion(ctx, p.version)
		})
	})
	if r.changedMeanwhile(err, p) {
		return false
	}
	r.renameFile(p.mig.Name, p.display)
	if err != nil {
		return false
	}
	n := len(p.mig.Statements)
	r.res.Steps = append(r.res.Steps, StepResult{Name: p.display, Checksum: p.mig.Checksum, Destructive: p.destructive,
		Statements: n, ResumedFrom: n, DurationMs: time.Since(begin).Milliseconds()})
	r.res.Recorded = append(r.res.Recorded, RecordedVersion{Version: p.version.Ref, CatalogHash: p.version.ref.hash()})
	r.res.Verdict = VerdictApplied
	r.logf("recorded %s: the schema already has version %s's hash", p.display, p.version.Ref)
	return true
}

// restartStep starts a partly applied step over, on the schema of its parent.
func (r *runner) restartStep(ctx context.Context, p *declPending, done int) bool {
	parentRef := p.parentRef
	err := r.retry(ctx, p.mig.Name, true, func() (int, error) {
		return 0, r.inTx(ctx, func() error {
			if err := r.guard(ctx, p.mig.Name, statusRunning, done); err != nil {
				return err
			}
			base, _, err := r.readBaseline(ctx)
			if err != nil || base == nil {
				return cmp.Or(err, runnerErrorf("the schema the ledger recorded was removed during the run"))
			}
			cat, err := readCatalog(ctx, r.catalogQuery(), r.decl.ns)
			if err != nil {
				return err
			}
			if !r.decl.sameSchema(base.version, parentRef) || cat.hash() != base.hash {
				return &hashMismatch{}
			}
			if err := r.ledgerWrite(ctx, p.mig.Name, resetRunning, p.mig.Name, statementsDigest(nil), p.mig.Checksum, r.in.RunID); err != nil {
				return err
			}
			if err := r.writeBaseline(ctx, parentRef, cat); err != nil {
				return err
			}
			return r.writeProgress(ctx, p.mig.Name, 0, cat, false)
		})
	})
	if r.changedMeanwhile(err, *p) {
		return false
	}
	r.renameFile(p.mig.Name, p.display)
	if err != nil {
		return false
	}
	p.done, p.newChecksum = 0, false
	r.logf("starting %s over: the schema is back at the schema before it", p.display)
	return true
}

// changedMeanwhile fails the run when the schema changed between planning and a unit
// that checked it again.
func (r *runner) changedMeanwhile(err error, p declPending) bool {
	var mismatch *hashMismatch
	if !errors.As(err, &mismatch) {
		return false
	}
	r.fail(RunError{File: p.display, Message: "the schema changed while the run started; run again"})
	return true
}

// checkParent checks, in a session of its own, that the database is still at the
// step's parent before the step starts. A database that moved refuses the run, with the
// difference from the schema the ledger recorded.
func (r *runner) checkParent(ctx context.Context, p declPending) bool {
	var live *catalog
	var base *baselineRecord
	if err := r.unit(ctx, true, func() error {
		var err error
		if live, err = r.readLiveCatalog(ctx, "the catalog read before step "+p.display); err != nil {
			return err
		}
		base, _, err = r.readBaseline(ctx)
		return err
	}); err != nil {
		file := ""
		var lockErr *catalogLockError
		if errors.As(err, &lockErr) {
			file = p.display
		}
		r.fail(filterError(err, file, 0))
		return false
	}
	lh := live.hash()
	if lh == *p.parent {
		return true
	}
	r.res.Lineage.Live = &lh
	msg := fmt.Sprintf("the schema changed after the run planned: before step %s it does not have the hash of version %s, the step's parent, so nothing more was applied", p.display, p.parentRef)
	if base != nil && base.hash != lh {
		r.res.Drift = driftResult(base.version, base.cat, live)
		msg += fmt.Sprintf(" (see drift: how the schema differs from %s, which the ledger recorded)", baselineName(base.version))
	}
	r.refuse(RunError{File: p.display, Message: msg + "; undo the change and run again"})
	return false
}

// refuseDrift refuses a database whose schema matches no version, with the difference
// from the schema the ledger last recorded.
func (r *runner) refuseDrift(base *baselineRecord, live *catalog) {
	switch {
	case base == nil:
		r.refuse(RunError{Message: "the schema matches no version of the lineage, and the ledger recorded no schema to compare it with"})
	case base.hash == live.hash():
		r.refuse(RunError{Message: fmt.Sprintf("the schema is %s's, which the ledger recorded, and the lineage does not list a version with its hash; run with a lineage that does", baselineName(base.version))})
	default:
		r.res.Drift = driftResult(base.version, base.cat, live)
		r.refuse(RunError{Message: fmt.Sprintf("the schema matches no version of the lineage: it drifted from %s, which the ledger recorded (see drift); only a version's own steps may change the owned namespaces", baselineName(base.version))})
	}
}

// refuseAdoption refuses a database the run cannot adopt; with the target's rows in the
// input, the result shows how the database differs from the target's schema.
func (r *runner) refuseAdoption(msg string, live *catalog) {
	if c := r.decl.target.ref; c != nil {
		r.res.Drift = driftResult(r.decl.target.Ref, c, live)
		msg += " (see drift: how the database differs from the target's schema)"
	}
	r.refuse(RunError{Message: msg})
}

// hashMismatch is the error of a unit that found the schema without the hash it needs:
// a step whose statements all ran without producing its version's schema, or a schema
// that changed while the run started.
type hashMismatch struct {
	// cat is the catalog read, when a step's own transaction read it.
	cat *catalog
}

func (*hashMismatch) Error() string { return "schema: the schema does not have the hash it should" }

// stepMismatch ends the run after step p ran all its statements without producing its
// version's schema. A transactional step was rolled back; a step that runs statement by
// statement stays partly applied, and the ledger records that its statements all ran
// without producing the hash, so every later run refuses the same way (resumeCheck).
func (r *runner) stepMismatch(ctx context.Context, p declPending, stepCat *catalog) {
	n := len(p.mig.Statements)
	var live *catalog
	var base *baselineRecord
	if err := r.retry(ctx, p.mig.Name, true, func() (int, error) {
		return 0, r.inTx(ctx, func() error {
			var err error
			if base, _, err = r.readBaseline(ctx); err != nil {
				return err
			}
			if live, err = readCatalog(ctx, r.catalogQuery(), r.decl.ns); err != nil {
				return err
			}
			if p.mig.Transactional {
				return nil
			}
			if err := r.guard(ctx, p.mig.Name, statusRunning, n); err != nil {
				return err
			}
			return r.writeProgress(ctx, p.mig.Name, n, live, true)
		})
	}); err != nil {
		return
	}
	r.refuseMismatch(p, n, live, base, cmp.Or(stepCat, live))
}

// refuseMismatch refuses step p, whose done statements ran without producing its
// version's schema, with the live hash, the difference from the schema before it and
// how stepCat, the schema the statements left, differs from the reference.
func (r *runner) refuseMismatch(p declPending, done int, live *catalog, base *baselineRecord, stepCat *catalog) {
	n, v := len(p.mig.Statements), p.version
	lh := live.hash()
	r.res.Lineage.Live = &lh
	what := "step " + p.display
	if p.kind == kindDeclarativeCreate {
		what = "the create script of version " + v.Ref
	}
	before := "the schema before it"
	if base != nil {
		before = baselineName(base.version)
	}
	var msg string
	if p.mig.Transactional {
		msg = fmt.Sprintf("%s does not produce version %s's schema: after its %d statements, run in one transaction, the schema did not have the hash of the version's reference schema, so the transaction was rolled back and nothing was recorded", what, v.Ref, n)
	} else {
		msg = fmt.Sprintf("%s does not produce version %s's schema: after all %d statements the schema does not have the hash of the version's reference schema, so the step stays partly applied at statement %d of %d and is not recorded as applied", what, v.Ref, n, done, n)
	}
	r.res.Mismatch = driftResult(v.Ref, v.ref, stepCat)
	msg += " (see mismatch: how the schema the statements left differs from the reference schema)"
	if base != nil && base.hash != lh {
		r.res.Drift = driftResult(base.version, base.cat, live)
		if !p.mig.Transactional {
			r.res.Drift.Step, r.res.Drift.StatementsDone = p.display, done
		}
		msg += fmt.Sprintf(" (see drift: how the schema differs from %s, the schema before the step)", before)
	}
	switch {
	case !p.mig.Transactional:
		msg += fmt.Sprintf("; every run refuses the same way until the owned namespaces have version %s's schema, which records the step, or %s's schema again, which runs the step from its start", v.Ref, before)
	case r.res.Drift != nil:
		msg += "; the schema also changed apart from the step: undo those changes and run again"
	default:
		msg += "; on this database the stored step does not produce the version's declared schema, and every run refuses it the same way"
	}
	r.refuse(RunError{File: p.display, Message: msg, Code: CodeStepMismatch})
}

// readLiveCatalog reads the owned namespaces' catalog in the current session, in
// read-only transactions, until two reads in a row agree. A read that times out waiting
// for a lock - a view's definition locks its base tables - is retried with the run's
// backoff, up to maxAttempts like a statement, and does not count as a change of the
// catalog; what names the read in the log and in the error when the lock outlasts that.
func (r *runner) readLiveCatalog(ctx context.Context, what string) (*catalog, error) {
	locked := 0
	read := func() (*catalog, error) {
		for {
			cat, err := r.readCatalogTx(ctx)
			var pgErr *pgconn.PgError
			if err == nil || !errors.As(err, &pgErr) || pgErr.Code != "55P03" || ctx.Err() != nil {
				if h := r.in.hooks; err == nil && h != nil && h.afterCatalogRead != nil {
					h.afterCatalogRead()
				}
				return cat, err
			}
			locked++
			// The read before a lock timeout still counts: two reads that agree show
			// the catalog the same at both.
			if r.backoffAfter(ctx, err, locked, what, 0) {
				continue
			}
			if ctx.Err() != nil {
				return nil, fmt.Errorf("%w: %w", ctx.Err(), err)
			}
			return nil, &catalogLockError{err: pgErr, what: what, attempts: locked}
		}
	}
	return readUntilStable(ctx, read, runnerErrorf("the catalog kept changing while the run read it"))
}

func (r *runner) readCatalogTx(ctx context.Context) (*catalog, error) {
	if err := r.exec(ctx, `BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY`); err != nil {
		return nil, err
	}
	defer r.rollback(ctx)
	return readCatalog(ctx, r.catalogQuery(), r.decl.ns)
}

// catalogQuery reads the catalog through the current unit's session.
func (r *runner) catalogQuery() catalogQuery { return sessionCatalogQuery(r.pc) }

// sessionCatalogQuery reads the catalog through session pc.
func sessionCatalogQuery(pc *pgconn.PgConn) catalogQuery {
	return func(ctx context.Context, q string, namespaces []string) ([]catalogRow, error) {
		var params [][]byte
		if namespaces != nil {
			params = [][]byte{[]byte(textArray(namespaces))}
		}
		res := pc.ExecParams(ctx, q, params, nil, nil, nil).Read()
		if res.Err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("%w: %w", ctx.Err(), res.Err)
			}
			return nil, runnerSQL(res.Err)
		}
		out := make([]catalogRow, len(res.Rows))
		for i, row := range res.Rows {
			out[i] = make(catalogRow, len(row))
			for j, v := range row {
				out[i][j] = sql.NullString{String: string(v), Valid: v != nil}
			}
		}
		return out, nil
	}
}

// textArray renders a text[] literal.
func textArray(items []string) string {
	quoted := make([]string, len(items))
	for i, s := range items {
		quoted[i] = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
	}
	return "{" + strings.Join(quoted, ",") + "}"
}

// recordVersion records v's catalog as the baseline, or returns a hashMismatch when it is not v's reference.
func (r *runner) recordVersion(ctx context.Context, v *declVersion) error {
	cat, err := readCatalog(ctx, r.catalogQuery(), r.decl.ns)
	if err != nil {
		return err
	}
	if cat.hash() != v.ref.hash() {
		return &hashMismatch{cat: cat}
	}
	return r.writeBaseline(ctx, v.Ref, cat)
}

// recordProgress runs in each transaction that records how far a step that runs
// statement by statement got, and records the schema it left.
func (r *runner) recordProgress(ctx context.Context, name string, done int) error {
	cat, err := readCatalog(ctx, r.catalogQuery(), r.decl.ns)
	if err != nil {
		return err
	}
	return r.writeProgress(ctx, name, done, cat, false)
}

// ownedEmptyQuery is databaseEmptyQuery over the owned namespaces ($1) only: they hold
// no relation, routine or free-standing type, and the owned namespaces other than public
// do not exist. Objects in other namespaces do not count.
var ownedEmptyQuery = strings.ReplaceAll(databaseEmptyQuery, userNamespace, `n.nspname OPERATOR(pg_catalog.=) ANY ($1::pg_catalog.text[])`)

// ownedEmpty reports whether the owned namespaces are empty (ownedEmptyQuery).
func (r *runner) ownedEmpty(ctx context.Context) (bool, error) {
	rows, err := r.query(ctx, ownedEmptyQuery, textArray(r.decl.ns))
	if err != nil {
		return false, err
	}
	return rows[0][0] == "t", nil
}

// initDeclarativeLedger creates what is missing of the ledger, records an adopted
// version and a baseline, in one transaction. For an empty database it checks again,
// inside that transaction, that the owned namespaces are still empty.
func (r *runner) initDeclarativeLedger(ctx context.Context, ledgerExists, baseTable, empty bool, adopt *ledgerRow, baseRef string, base *catalog) error {
	err := r.inTx(ctx, func() error {
		if err := r.harden(ctx); err != nil {
			return err
		}
		if empty {
			still, err := r.ownedEmpty(ctx)
			if err != nil {
				return err
			}
			if !still {
				return runnerErrorf("the database stopped being empty while the run started; run again")
			}
		}
		if !ledgerExists {
			for _, ddl := range ledgerDDL {
				if err := r.exec(ctx, ddl); err != nil {
					return err
				}
			}
			if err := r.exec(ctx, `INSERT INTO zentoris.schema_state (initial_replay) VALUES (false)`); err != nil {
				return err
			}
		}
		if !baseTable {
			if err := r.exec(ctx, baselineDDL); err != nil {
				return err
			}
		}
		if adopt != nil {
			if err := r.ledgerWrite(ctx, adopt.name, insertApplied, adopt.name, adopt.checksum, adopt.kind, "0", "", r.in.RunID); err != nil {
				return err
			}
		}
		if base != nil {
			return r.writeBaseline(ctx, baseRef, base)
		}
		return nil
	})
	if err == nil && adopt != nil {
		r.expect[adopt.name] = true
	}
	return err
}
