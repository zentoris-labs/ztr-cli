package schema

import (
	"io"
	"regexp"
	"time"
)

// ResultFormat is the version of the apply Result's JSON shape. It changes only when a
// field changes meaning or is removed; adding a field, a verdict or a note rule keeps it.
const ResultFormat = 1

// Verdict is the outcome of a migration run: one of the Verdict constants. A later
// version may add a value.
type Verdict string

// Verdicts of a migration run.
const (
	// VerdictApplied: every pending step was applied.
	VerdictApplied Verdict = "applied"
	// VerdictUpToDate: nothing was pending (an adoption may still have been recorded).
	VerdictUpToDate Verdict = "up-to-date"
	// VerdictNeedsApproval: a pending step is not approved; nothing was applied.
	VerdictNeedsApproval Verdict = "needs-approval"
	// VerdictRefused: the input, the files or the database's state do not allow the run
	// (a checksum drift, a non-empty database with no ledger and nothing to adopt, a
	// refused file); running it again refuses the same way until that changes. Nothing
	// was applied, except by a declarative run that applied steps before it refused one:
	// those stay applied (Result.Steps), and a refused step that runs statement by
	// statement stays partly applied as the error says.
	VerdictRefused Verdict = "refused"
	// VerdictFailed: a statement or the connection failed. Steps finished before the
	// failure stay applied; a transactional step that failed left nothing.
	VerdictFailed Verdict = "failed"
)

// ApprovalRule says which pending steps a run may apply without being named in
// ApplyInput.Approved.
type ApprovalRule string

const (
	// ApproveAll approves every pending step.
	ApproveAll ApprovalRule = "all"
	// ApproveAdditiveOnly approves every step that is not destructive (see
	// FileReport.Destructive); a destructive step must be named in Approved.
	ApproveAdditiveOnly ApprovalRule = "additive-only"
	// ApproveNone approves only the steps named in Approved.
	ApproveNone ApprovalRule = "none"
)

// AdoptToolDbUp is the Adoption tool for a DbUp journal table.
const AdoptToolDbUp = "dbup"

// Adoption names another tool's journal to take over while the ledger is empty.
type Adoption struct {
	// Tool is the tool that wrote the journal; only AdoptToolDbUp is supported. A DbUp
	// journal reading scripts from a directory stores each script's bare file name.
	Tool string `json:"tool"`
	// Table is the journal table as "<schema>.<table>", each part a plain identifier
	// matched exactly (case-sensitive), for example "public.app_schemaversions".
	Table string `json:"table"`
}

// ApplyInput is what one migration run applies, and the rules it follows.
type ApplyInput struct {
	// Files is the target set: every *.sql file of the version, name -> content.
	Files map[string][]byte
	// Adopt names another tool's journal to take over when the ledger is empty.
	Adopt *Adoption
	// Baseline names a file of Files to treat, with every file sorting before it, as
	// already applied when the ledger is empty. It excludes Adopt.
	Baseline string
	// Approval is the rule for pending steps; it is required.
	Approval ApprovalRule
	// Approved names steps (file names) approved beyond the rule.
	Approved []string
	// RunID identifies the run in the ledger; 1-128 characters of A-Z a-z 0-9 . _ : -.
	// Empty means a random one.
	RunID string
	// Log receives one line per event (a step started or finished, a retry, a NOTICE or
	// WARNING a migration statement raised). Every line is filtered like RunError. Nil
	// discards the log.
	Log io.Writer
	// ConcurrentLockTimeout is the lock_timeout of the statements that run alone and take
	// only a SHARE UPDATE EXCLUSIVE lock on their table: CREATE INDEX CONCURRENTLY,
	// REINDEX ... CONCURRENTLY, DROP INDEX CONCURRENTLY, and the run's own cleanup drop
	// of an INVALID index. Such a statement blocks no reads or writes while it waits, but
	// it waits for every older transaction in the database, so each of its waits is bounded by
	// this instead of the run's short lock_timeout. It bounds each wait, not the statement: one
	// statement may wait several times, so only ctx bounds its total time. A wait that
	// runs out fails the statement without another attempt. Zero means ten minutes; a
	// value below a millisecond is one millisecond; the largest is 2147483647ms.
	ConcurrentLockTimeout time.Duration

	hooks *applyHooks
}

// applyHooks are test seams; nil fields take the defaults.
type applyHooks struct {
	lockTimeout time.Duration
	maxAttempts int
	backoff     func(attempt int) time.Duration
	// afterUnit runs after each committed unit of a step (a transaction, or a statement
	// that runs alone) with the statements done so far and the backend's process id.
	afterUnit func(file string, done int, pid uint32)
	// onLockTimeout runs after a statement or a catalog read hit lock_timeout, before
	// the backoff; a catalog read passes its name as file.
	onLockTimeout func(file string, attempt int)
	// lockPoll is the pause between attempts to take the advisory lock.
	lockPoll time.Duration
	// keepAliveEvery is the interval of the lock connection's keep-alive query, and
	// onKeepAlive runs after each one.
	keepAliveEvery time.Duration
	onKeepAlive    func()
	// unitServer rewrites the server identity a unit's session reports, so a test can
	// make a unit's session look like it reached another server than the lock's.
	unitServer func(id string) string
	// afterPlan runs after a declarative run's planning unit, before it writes anything.
	afterPlan func()
	// afterCatalogRead runs after each read of a declarative run's live catalog that
	// did not fail, before it is compared with the read before.
	afterCatalogRead func()
}

// defaultConcurrentLockTimeout is the lock_timeout of a concurrent index statement (see
// ApplyInput.ConcurrentLockTimeout) when the input sets none. Such a statement waits, as
// lock waits, for every transaction that writes to its table and for every transaction in
// the database whose snapshot is older than its build - a long report or a pg_dump
// backup included, even one that never reads the table. Its lock request blocks no reads
// or writes while it waits, so it gets far longer than the run's short lock_timeout: ten
// minutes per wait, long enough to outwait an ordinary long reader (a backup that runs
// longer still fails the statement). lock_timeout bounds each wait on its own, and one
// statement may wait several times - for the table's writers, again before it validates
// the index, and once for each older snapshot in turn - and the cleanup that drops the
// INVALID index a failed build left waits the same way. So no multiple of this value
// bounds a statement's total time: each wait makes progress, the set of older
// transactions is finite, and only the caller's context (its deadline or cancel) bounds
// the whole run. A wait that runs out fails the statement without another attempt.
const defaultConcurrentLockTimeout = 10 * time.Minute

// Run defaults: a short lock_timeout, a bounded number of attempts and a capped
// exponential backoff between them.
const (
	defaultLockTimeout = 3 * time.Second
	// maxConcurrentLockTimeout is the largest ApplyInput.ConcurrentLockTimeout, the
	// largest lock_timeout PostgreSQL accepts.
	maxConcurrentLockTimeout = (1<<31 - 1) * time.Millisecond
	defaultMaxAttempts       = 6
	maxBackoff               = 30 * time.Second
	defaultLockPoll          = 500 * time.Millisecond
	// defaultKeepAlive is how often the lock connection is used while units run.
	defaultKeepAlive = 10 * time.Second
)

func defaultBackoff(attempt int) time.Duration {
	return min(time.Second<<min(attempt-1, 10), maxBackoff)
}

// Result is the JSON document a migration run returns.
type Result struct {
	// Format is ResultFormat.
	Format int `json:"format"`
	// RunID identifies the run in the ledger.
	RunID string `json:"runId"`
	// Verdict is one of the Verdict constants.
	Verdict Verdict `json:"verdict"`
	// EmptyDatabase is true when the ledger was empty, nothing was adopted and the
	// database held no objects of its own: every file is replayed, approved or not.
	EmptyDatabase bool `json:"emptyDatabase"`
	// InitialReplay is true while the database's first replay is not finished: from an
	// empty database until the first run that ends applied. Every pending file is
	// approved during it.
	InitialReplay bool `json:"initialReplay"`
	// Adopted reports what an empty ledger took over, when it took over anything.
	Adopted *AdoptionResult `json:"adopted,omitempty"`
	// Lineage reports where a declarative run found the database (ApplyDeclarative only).
	Lineage *LineageResult `json:"lineage,omitempty"`
	// Drift is the difference between the database and a schema a declarative run
	// knows (DriftResult.Baseline), when it refused the schema it found.
	Drift *DriftResult `json:"drift,omitempty"`
	// Steps are the steps this run applied, in order.
	Steps []StepResult `json:"steps"`
	// Pending are the pending steps this run did not apply (all of them for
	// needs-approval; the failed one and those after it for failed).
	Pending []PendingStep `json:"pending"`
	// Notes are warnings that did not stop the run.
	Notes []Finding `json:"notes"`
	// Errors explain a refused or failed run, filtered so they never carry row data.
	Errors []RunError `json:"errors"`
	// DurationMs is the run's wall time in milliseconds.
	DurationMs int64 `json:"durationMs"`
}

// AdoptionResult reports an adoption.
type AdoptionResult struct {
	// Tool is "dbup", "baseline" or, for a declarative schema, "hash".
	Tool string `json:"tool"`
	// Version is the version whose hash the database matched (hash only).
	Version string `json:"version,omitempty"`
	// Table is the adopted journal table (dbup only).
	Table string `json:"table,omitempty"`
	// Baseline is the baseline file (baseline only).
	Baseline string `json:"baseline,omitempty"`
	// Files counts the files recorded as applied.
	Files int `json:"files"`
}

// StepResult is one applied step.
type StepResult struct {
	Name          string `json:"name"`
	Checksum      string `json:"checksum"`
	Transactional bool   `json:"transactional"`
	Destructive   bool   `json:"destructive"`
	Statements    int    `json:"statements"`
	// ResumedFrom counts the statements an earlier run had already applied; 0 for a
	// step that started in this run.
	ResumedFrom int `json:"resumedFrom"`
	// Retries counts the statements and transactions of the step, and the catalog reads
	// right before it, retried after a lock timeout.
	Retries    int   `json:"retries"`
	DurationMs int64 `json:"durationMs"`
}

// PendingStep is a pending step the run did not apply.
type PendingStep struct {
	Name        string `json:"name"`
	Destructive bool   `json:"destructive"`
	Approved    bool   `json:"approved"`
}

// Note rule ids of a Result.
const (
	noteMissing         = "missing"
	noteJournalExtra    = "journal-file-not-in-set"
	noteJournalBadNames = "journal-name-invalid"
	noteInvalidIndex    = "invalid-index-remains"
	noteSchemaAhead     = "schema-ahead"
)

var (
	runIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	identPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_$]{0,62}$`)
)
