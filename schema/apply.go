package schema

import (
	"context"
	"io"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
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

	hooks *applyHooks
}

// applyHooks are test seams; nil fields take the defaults.
type applyHooks struct {
	lockTimeout time.Duration
	maxAttempts int
	backoff     func(attempt int) time.Duration
	// concurrentLockTimeout replaces defaultConcurrentLockTimeout.
	concurrentLockTimeout time.Duration
	// afterUnit runs after each committed unit of a step (a transaction, or a statement
	// that runs alone) with the statements done so far and the backend's process id.
	afterUnit func(file string, done int, pid uint32)
	// onLockTimeout runs after a statement or a catalog read hit lock_timeout, before
	// the backoff; a catalog read passes its name as file.
	onLockTimeout func(file string, attempt int)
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
	// afterScratchCreate runs after a scratch database was created, before the run
	// connects to it; connectScratch replaces how the run connects to it.
	afterScratchCreate func(name string)
	connectScratch     func(ctx context.Context, cfg *pgconn.Config) (*pgconn.PgConn, error)
	// replayStatementTimeout replaces replayStatementTimeout.
	replayStatementTimeout time.Duration
}

// defaultConcurrentLockTimeout bounds each lock wait of a concurrent index statement,
// which waits for every older transaction in the database: far longer than the run's
// short lock_timeout, since its lock request blocks no reads or writes.
const defaultConcurrentLockTimeout = 10 * time.Minute

// Run defaults: a short lock_timeout, a bounded number of attempts and a capped
// exponential backoff between them.
const (
	defaultLockTimeout = 3 * time.Second
	defaultMaxAttempts = 6
	maxBackoff         = 30 * time.Second
	defaultLockPoll    = 500 * time.Millisecond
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
	// Mismatch is, when a declarative run refused a schema that does not have a
	// reference schema's hash (CodeStepMismatch, CodeSetupMismatch), how the database
	// differs from that reference (DriftResult.Baseline is its version): "added" rows only
	// the database has, "removed" rows only the reference has.
	Mismatch *DriftResult `json:"mismatch,omitempty"`
	// Recorded lists, for a declarative run, the versions whose catalog hash the run
	// found or recorded on this database, in the order it did: the version an adoption
	// recorded, each step it applied and the version it found the database at when
	// nothing was pending. The hash is the one HashCatalog computes for the database.
	Recorded []RecordedVersion `json:"recorded,omitempty"`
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

// RecordedVersion is a version of a declarative schema and the catalog hash it has on the
// database a run applied it to.
type RecordedVersion struct {
	Version     string      `json:"version"`
	CatalogHash CatalogHash `json:"catalogHash"`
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
