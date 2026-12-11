package schema

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// ErrOtherServer is the error of a run one of whose sessions reached another server than
// the one holding the run's lock. It is the only refusal that can clear on a retry. It
// may end the run as refused or as failed, so match it by errors.Is on the error Apply
// returns or on an entry of Result.Errors, or by the entry's Code, CodeOtherServer.
var ErrOtherServer = errors.New("schema: " + otherServerMessage)

// otherServerMessage is ErrOtherServer's text without the package prefix, as
// RunError.Message carries it.
const otherServerMessage = "a session of the run reached another server than the one holding the run's lock; name one server in the connection settings"

// RunError.Code values.
const (
	// CodeOtherServer is the code of ErrOtherServer.
	CodeOtherServer = "other-server"
	// CodeStepMismatch: a declarative step, or the create script, ran without producing
	// the hash of its version's reference schema. The verdict is refused; a step that
	// runs in one transaction was rolled back, any other stays partly applied.
	CodeStepMismatch = "step-mismatch"
	// CodeNoCreateDB: the run's role may not create the scratch database a declarative
	// run builds a reference schema on (it lacks CREATEDB). The verdict is refused and
	// nothing was applied.
	CodeNoCreateDB = "no-createdb"
	// CodeDeclaredFailed: a statement of a version's declared schema failed on the
	// scratch database, so its reference schema could not be built. The error carries
	// the statement and its SQLSTATE. The verdict is refused and nothing was applied.
	CodeDeclaredFailed = "declared-failed"
	// CodeDeclaredMissing: the input does not hold the declared schema of a version the
	// run needs a reference schema of; File is "declared:" and the version. The verdict is
	// refused and nothing was applied; run again with that version's declared schema.
	CodeDeclaredMissing = "declared-missing"
	// CodeNotOwnerMember: the run's role may not create a database owned by the
	// database's owner, which the scratch database a reference schema is built on needs.
	// The verdict is refused and nothing was applied.
	CodeNotOwnerMember = "not-owner-member"
	// CodeSetupMismatch: before a step that cannot run in one transaction, the reference
	// schema of its parent, built on this server, does not have the database's hash: the
	// server's setup, not the step, makes them differ. The verdict is refused and the step
	// was not started; Result.Mismatch shows the rows that differ.
	CodeSetupMismatch = "setup-mismatch"
	// CodeScratchNoConnect: the run's role may not connect to the scratch database it
	// created (CONNECT was revoked from PUBLIC on new databases). The verdict is refused
	// and nothing was applied.
	CodeScratchNoConnect = "scratch-no-connect"
	// CodeScratchRejected: the server rejected the run's connection to the scratch
	// database it created (pg_hba.conf or authentication). The verdict is refused and
	// nothing was applied.
	CodeScratchRejected = "scratch-rejected"
)

// RunError is one error of a migration run. It never carries text the database server
// wrote: any server message, DETAIL, HINT, CONTEXT or WHERE can hold values read from
// rows (a failed cast echoes its input, a missing relation its name), in any SQLSTATE
// class. A server error is reported by its SQLSTATE, its condition name, the file, the
// statement and the position of the error within the statement.
type RunError struct {
	// SQLState is PostgreSQL's five-character error code; empty for an error that did
	// not come from the server (a lost connection, a cancelled run, a refusal).
	SQLState string `json:"sqlstate,omitempty"`
	// Condition is the SQLSTATE's condition name, for example "undefined_table".
	Condition string `json:"condition,omitempty"`
	// File is the migration file being applied, when the error belongs to one.
	File string `json:"file,omitempty"`
	// Statement is the 1-based statement index within File; omitted when the error is
	// not about one statement.
	Statement int `json:"statement,omitempty"`
	// Position is the 1-based character offset of the error within the statement, when
	// the server gives one.
	Position int `json:"position,omitempty"`
	// Message explains an error the runner itself raised (a refusal, a lost lock, a lost
	// connection). It is never the server's message.
	Message string `json:"message,omitempty"`
	// Code is a stable name for an error a caller may act on, such as CodeOtherServer;
	// empty for any other.
	Code string `json:"code,omitempty"`
	// Fix is a statement that removes the cause of a refusal, when there is one: for a
	// global default privilege, the ALTER DEFAULT PRIVILEGES to run as its role.
	Fix string `json:"fix,omitempty"`

	// ctx is context.Canceled or context.DeadlineExceeded when the run's context ended
	// it, else nil; Unwrap returns it.
	ctx error
}

// Unwrap returns context.Canceled or context.DeadlineExceeded when the run's context
// ended the run, so errors.Is matches them; for any other error it returns nil. It never
// returns a driver or server error, whose text a RunError does not carry.
func (e RunError) Unwrap() error { return e.ctx }

// Is reports whether e is the error target names: ErrOtherServer matches an error whose
// Code is CodeOtherServer.
func (e RunError) Is(target error) bool {
	return target == ErrOtherServer && e.Code == CodeOtherServer
}

// Error renders the error as one line.
func (e RunError) Error() string {
	var b strings.Builder
	b.WriteString("schema:")
	if e.File != "" {
		fmt.Fprintf(&b, " %s", e.File)
		if e.Statement > 0 {
			fmt.Fprintf(&b, " statement %d", e.Statement)
		}
		b.WriteString(":")
	}
	if e.SQLState != "" {
		fmt.Fprintf(&b, " SQLSTATE %s", e.SQLState)
		if e.Condition != "" {
			fmt.Fprintf(&b, " (%s)", e.Condition)
		}
		if e.Position > 0 {
			fmt.Fprintf(&b, " at position %d", e.Position)
		}
		if e.Message != "" {
			b.WriteString(":")
		}
	}
	if e.Message != "" {
		fmt.Fprintf(&b, " %s", e.Message)
	}
	return b.String()
}

// runnerError marks an error whose text the runner wrote itself and may report.
type runnerError struct{ msg string }

func (e *runnerError) Error() string { return e.msg }

func runnerErrorf(format string, args ...any) error {
	return &runnerError{fmt.Sprintf(format, args...)}
}

// runnerSQLError is a server error in SQL the runner itself sent (the ledger, the lock,
// session settings), not in a migration statement: it is reported with its SQLSTATE but
// without a position, which would point into the runner's SQL, not the file. It unwraps
// to the server error, so a lock timeout is still retried.
type runnerSQLError struct{ err *pgconn.PgError }

func (e *runnerSQLError) Error() string { return "the runner's own SQL failed: SQLSTATE " + e.err.Code }
func (e *runnerSQLError) Unwrap() error { return e.err }

// catalogLockError is a catalog read of the run that kept timing out waiting for a
// lock, attempts times.
type catalogLockError struct {
	err      *pgconn.PgError
	what     string
	attempts int
}

func (e *catalogLockError) Error() string {
	return fmt.Sprintf("schema: %s timed out waiting for a lock %d times", e.what, e.attempts)
}

// runnerSQL marks a server error as the runner's own; other errors pass unchanged.
func runnerSQL(err error) error {
	var pgErr *pgconn.PgError
	if err == nil || !errors.As(err, &pgErr) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var own *runnerSQLError
	if errors.As(err, &own) {
		return err
	}
	return &runnerSQLError{pgErr}
}

// limitError is a statement that ran into a time limit of its own: its statement
// timeout (SQLSTATE 57014) or its lock timeout (55P03). It unwraps to the server error,
// so a lock timeout is still retried.
type limitError struct {
	err  *pgconn.PgError
	what string // "timeout" or "lock timeout"
	ms   int64
}

func (e *limitError) Error() string { return e.err.Error() }
func (e *limitError) Unwrap() error { return e.err }

// statementLimit marks the error of statement s, which ran for elapsed, as its own time
// limit when s has the limit the error is about, the server raised the error from its
// interrupt handler - where statement_timeout and lock_timeout fire - the statement ran
// at least that long and the run's context did not end it. The handler is read from
// the error's routine, which the server never localizes; an error without it, or from
// anywhere else, passes unchanged: a NOWAIT or SKIP LOCKED failure is 55P03 too, and a
// cancel from another session is 57014 from the same handler but before the limit.
func statementLimit(ctx context.Context, err error, s Statement, elapsed time.Duration) error {
	var pgErr *pgconn.PgError
	if ctx.Err() != nil || !errors.As(err, &pgErr) || pgErr.Routine != "ProcessInterrupts" {
		return err
	}
	ms := elapsed.Milliseconds()
	switch {
	case pgErr.Code == "57014" && s.timeoutMs > 0 && ms >= s.timeoutMs:
		return &limitError{err: pgErr, what: "timeout", ms: s.timeoutMs}
	case pgErr.Code == "55P03" && s.lockTimeoutMs > 0 && ms >= s.lockTimeoutMs:
		return &limitError{err: pgErr, what: "lock timeout", ms: s.lockTimeoutMs}
	}
	return err
}

// finalWait is a lock wait under the concurrent lock timeout that ran out: the run
// waited that long already, so the error is not retried. It unwraps to the error.
type finalWait struct{ err error }

func (e *finalWait) Error() string { return e.err.Error() }
func (e *finalWait) Unwrap() error { return e.err }

// longWaitLimit marks the error of a statement or cleanup drop that ran for elapsed under
// a lock timeout of lockMs as a finalWait when it is that lock timeout (SQLSTATE 55P03
// from the server's interrupt handler after at least lockMs, the run's context not
// ended). A migration statement's (a server error, not the runner's own) is also its own
// limit (limitError), so the run's error says which limit ran out.
func longWaitLimit(ctx context.Context, err error, lockMs int64, elapsed time.Duration) error {
	var pgErr *pgconn.PgError
	if ctx.Err() != nil || !errors.As(err, &pgErr) || pgErr.Code != "55P03" || pgErr.Routine != "ProcessInterrupts" || elapsed.Milliseconds() < lockMs {
		return err
	}
	var own *runnerSQLError
	if errors.As(err, &own) {
		return &finalWait{err}
	}
	return &finalWait{&limitError{err: pgErr, what: "lock timeout", ms: lockMs}}
}

// sessionRefused is a unit that could not get a session: the server kept refusing new
// connections for the run's attempts. Nothing of the unit ran.
type sessionRefused struct {
	code     string
	attempts int
}

func (e *sessionRefused) Error() string {
	return fmt.Sprintf("the server refused a new session %d times (SQLSTATE %s)", e.attempts, e.code)
}

// filterError turns any error met while applying file's statement (1-based; 0 for
// none) into a RunError, keeping no text the server or the driver wrote.
func filterError(err error, file string, statement int) RunError {
	re := RunError{File: file, Statement: statement}
	var pgErr *pgconn.PgError
	var own *runnerError
	var ownSQL *runnerSQLError
	var refused *sessionRefused
	var limit *limitError
	var catalogLock *catalogLockError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		re.Message, re.ctx = "the run's deadline passed", context.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		re.Message, re.ctx = "the run was cancelled", context.Canceled
	case errors.Is(err, ErrOtherServer):
		re.Code, re.Message = CodeOtherServer, otherServerMessage
	case errors.As(err, &refused):
		re.SQLState, re.Condition = refused.code, conditionNames[refused.code]
		re.Message = fmt.Sprintf("the server refused a new session %d times; the next unit did not start, and a later run resumes from there", refused.attempts)
	case errors.As(err, &catalogLock):
		re.SQLState, re.Condition = catalogLock.err.Code, conditionNames[catalogLock.err.Code]
		re.Message = fmt.Sprintf("%s timed out waiting for a lock %d times: another session held a lock the catalog read needs (a view's or rule's definition locks its base tables)", catalogLock.what, catalogLock.attempts)
	case errors.As(err, &ownSQL):
		re.SQLState, re.Condition = ownSQL.err.Code, conditionNames[ownSQL.err.Code]
		re.Statement = 0
		re.Message = "a statement of the runner itself failed, not one of the file"
	case errors.As(err, &limit):
		re.SQLState, re.Condition = limit.err.Code, conditionNames[limit.err.Code]
		re.Message = fmt.Sprintf("the statement exceeded its %s of %dms", limit.what, limit.ms)
	case errors.As(err, &pgErr):
		re.SQLState = pgErr.Code
		re.Condition = conditionNames[pgErr.Code]
		re.Position = int(pgErr.Position)
	case errors.As(err, &own):
		re.Message = own.msg
	default:
		re.Message = "the connection to the database failed"
	}
	return re
}

// noticeLine renders a server NOTICE or WARNING for the run's log: its severity (the
// non-localized field) and SQLSTATE, never its text.
func noticeLine(n *pgconn.Notice, file string, statement int) string {
	var b strings.Builder
	b.WriteString(strings.ToLower(cmp.Or(n.SeverityUnlocalized, "notice")))
	if file != "" {
		fmt.Fprintf(&b, " in %s", file)
		if statement > 0 {
			fmt.Fprintf(&b, " statement %d", statement)
		}
	}
	fmt.Fprintf(&b, ": SQLSTATE %s", n.Code)
	return b.String()
}
