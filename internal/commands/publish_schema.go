package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/zentoris-labs/ztr-cli/internal/api"
)

// The compile states a version's schema moves through. A version without a schema has none.
const (
	schemaCompiling = "compiling"
	schemaReady     = "ready"
	schemaRejected  = "rejected"
)

// schemaPollInterval is the pause between two reads of a compiling schema (and after a read
// that failed for a passing reason), and schemaWaitMax bounds the whole wait. Package vars so
// tests can shrink them.
var (
	schemaPollInterval = 2 * time.Second
	schemaWaitMax      = 10 * time.Minute
)

// errSchemaRejected is the error of a publish whose version's schema was rejected; callers add
// where the reasons are (the printed report, or that there is none).
var errSchemaRejected = errors.New("the version's schema was rejected")

// errNoCompileStatus is a read of a version that, by the publish's answer, has a schema, but that
// came back without a compile status.
var errNoCompileStatus = errors.New("the schema endpoint answered without a compile status")

// retryLogEvery spaces the "trying again" lines of a wait that keeps failing to read.
const retryLogEvery = time.Minute

// versionSchema is the part of a version's schema publish reads: where its compile stands and
// the report. The report is kept as sent, for the JSON result, and decoded for the readable one.
type versionSchema struct {
	Status string          `json:"status"`
	Type   string          `json:"type"`
	Hash   string          `json:"hash"`
	Report json.RawMessage `json:"report"`
}

// compileReport is the compile report as the readable summary needs it.
type compileReport struct {
	Accepted        bool             `json:"accepted"`
	Files           []compileFile    `json:"files"`
	Refusals        []compileFinding `json:"refusals"`
	Lint            []compileFinding `json:"lint"`
	OmittedFindings int              `json:"omittedFindings"`
}

type compileFile struct {
	Name               string           `json:"name"`
	Refused            bool             `json:"refused"`
	Destructive        bool             `json:"destructive"`
	Refusals           []compileFinding `json:"refusals"`
	DestructiveChanges []compileFinding `json:"destructiveChanges"`
	Hazards            []compileFinding `json:"hazards"`
	Lint               []compileFinding `json:"lint"`
}

type compileFinding struct {
	File      string `json:"file"`
	Line      int    `json:"line"`
	Statement int    `json:"statement"`
	Rule      string `json:"rule"`
	Message   string `json:"message"`
	// Lines go with a declarative refusal: the line its message tells the author to add, or the
	// schema dump lines its message refers to. OmittedLines counts those the platform left out.
	Lines        []string `json:"lines"`
	OmittedLines int      `json:"omittedLines"`
}

// schemaWait is one publish's wait for its version's schema compile.
type schemaWait struct {
	d         *deps
	progress  io.Writer
	serviceID string
	versionID string
	// postStatus is the compile status the publish answered with: what the wait falls back on
	// when a read answers without one.
	postStatus string
}

func (w schemaWait) path() string {
	return "/services/" + url.PathEscape(w.serviceID) + "/versions/" + url.PathEscape(w.versionID) + "/schema"
}

// published says what every failure of the wait has to: the version exists, so publishing again
// adds another one, and where its compile outcome can be read later. The CLI has no command
// for that yet.
func (w schemaWait) published() string {
	return fmt.Sprintf("the version is published: %s; do not publish again - the compile outcome is on the "+
		"version's page in the console and at GET /api%s", w.versionID, w.path())
}

// interrupted is the error of a wait cut short by a signal, mid-read or mid-sleep alike.
func (w schemaWait) interrupted() error {
	return errors.New("interrupted while waiting for the schema compile; " + w.published())
}

// timedOut is the error of a wait that ran out. lastErr is the failure of the latest read when
// no read succeeded after it: then what is known is that the result could not be read, not that
// the schema is still compiling.
func (w schemaWait) timedOut(lastErr error) error {
	if lastErr != nil {
		return fmt.Errorf("the schema compile result could not be read within %s: %w; %s",
			humanDuration(schemaWaitMax), lastErr, w.published())
	}
	return fmt.Errorf("the schema was still compiling after %s; it keeps compiling on the platform and the "+
		"version is not deployable until it is ready; %s", humanDuration(schemaWaitMax), w.published())
}

// readFailed is a read that failed for good: a 4xx other than 429, or an error that is not the
// network's.
func (w schemaWait) readFailed(err error) error {
	var apiErr *api.Error
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusForbidden {
		return fmt.Errorf("the schema compile result could not be read: %w (a 403 here usually means the token "+
			"lacks the main:services:read scope); %s", err, w.published())
	}
	return fmt.Errorf("the schema compile result could not be read: %w; %s", err, w.published())
}

// readOutcome sorts the error of one read: nil and a retry pause when the read may be tried again
// (the network, a 5xx, a 429), else the error the wait ends with. parent is the command's context,
// which a signal cancels; ctx is the wait's, which also carries its deadline.
// lastErr is the failure of the read before this one, when it failed too.
func (w schemaWait) readOutcome(parent, ctx context.Context, err, lastErr error) (time.Duration, error) {
	if parent.Err() != nil {
		return 0, w.interrupted()
	}
	// Only the wait's own deadline is a timeout: the HTTP client's per-request timeout matches
	// DeadlineExceeded too, and is a network error to retry.
	if ctx.Err() != nil && errors.Is(err, context.DeadlineExceeded) {
		return 0, w.timedOut(lastErr)
	}
	var apiErr *api.Error
	if errors.As(err, &apiErr) {
		if apiErr.Status == http.StatusTooManyRequests || apiErr.Status >= 500 {
			if apiErr.RetryAfter > 0 {
				return apiErr.RetryAfter, nil
			}
			return schemaPollInterval, nil
		}
		return 0, w.readFailed(err)
	}
	var netErr *url.Error
	if errors.As(err, &netErr) {
		return schemaPollInterval, nil
	}
	return 0, w.readFailed(err)
}

// wait reads the version's schema until its compile leaves `compiling`, within schemaWaitMax. It
// reads at least once, because only the schema endpoint carries the report. A read that answers
// without a compile status contradicts the publish, which said there is a schema: the wait falls
// back on the publish's status - a terminal one is the outcome, without a report; `compiling`
// keeps the wait going, as a failed read.
func (w schemaWait) wait(parent context.Context) (*versionSchema, error) {
	ctx, cancel := context.WithTimeout(parent, schemaWaitMax)
	defer cancel()
	announced := false
	var (
		lastErr    error // the latest read's failure, nil once a read succeeds
		lastLog    time.Time
		unreported int // failed reads since the last "trying again" line
	)
	for {
		var got versionSchema
		pause := schemaPollInterval
		err := w.d.api.Do(ctx, http.MethodGet, w.path(), nil, "", &got)
		if err == nil && got.Status == "" {
			switch w.postStatus {
			case schemaReady, schemaRejected:
				return &versionSchema{Status: w.postStatus}, nil
			}
			err = errNoCompileStatus
		}
		switch {
		case errors.Is(err, errNoCompileStatus):
			lastErr = err
		case err != nil:
			retry, ferr := w.readOutcome(parent, ctx, err, lastErr)
			if ferr != nil {
				return nil, ferr
			}
			lastErr = err
			pause = retry
		default:
			lastErr = nil
			switch got.Status {
			case schemaReady, schemaRejected:
				return &got, nil
			case schemaCompiling:
			default:
				return nil, fmt.Errorf("the schema reports an unknown compile status %q; %s",
					sanitize(got.Status), w.published())
			}
			if !announced {
				fmt.Fprintf(w.progress, "waiting for the schema compile (at most %s)\n", humanDuration(schemaWaitMax))
				announced = true
			}
		}
		if lastErr != nil {
			// The first failure is reported at once, later ones at most once a minute.
			unreported++
			if lastLog.IsZero() || time.Since(lastLog) >= retryLogEvery {
				fmt.Fprintf(w.progress, "reading the schema compile result failed, trying again: %v", lastErr)
				if unreported > 1 {
					fmt.Fprintf(w.progress, " (%d failed reads since the last message)", unreported)
				}
				fmt.Fprintln(w.progress)
				lastLog, unreported = time.Now(), 0
			}
		}
		select {
		case <-ctx.Done():
			if parent.Err() != nil {
				return nil, w.interrupted()
			}
			return nil, w.timedOut(lastErr)
		case <-time.After(pause):
		}
	}
}

// humanDuration writes a whole number of minutes the way the help text does ("10 minutes").
func humanDuration(d time.Duration) string {
	switch {
	case d == time.Minute:
		return "1 minute"
	case d > 0 && d%time.Minute == 0:
		return fmt.Sprintf("%d minutes", d/time.Minute)
	}
	return d.String()
}

// sanitize replaces control characters in text from the platform, so a finding cannot move the
// cursor or rewrite earlier lines of the terminal it is printed on.
func sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

// printCompileReport writes the readable compile report: every refusal, every flagged file and
// every warning, each finding's message as the platform wrote it (a refusal's message carries
// the fix) and then its lines, such as the line to add, with control characters blanked.
func printCompileReport(w io.Writer, s *versionSchema) {
	fmt.Fprintf(w, "schema %s", s.Status)
	if s.Type != "" {
		fmt.Fprintf(w, " (%s)", sanitize(s.Type))
	}
	fmt.Fprintln(w)
	if len(s.Report) == 0 || string(s.Report) == "null" {
		if s.Status == schemaRejected {
			fmt.Fprintln(w, "  the platform gave no compile report")
		}
		return
	}
	var r compileReport
	if err := json.Unmarshal(s.Report, &r); err != nil {
		fmt.Fprintf(w, "  the compile report could not be read: %v\n", err)
		return
	}
	for _, f := range r.Refusals {
		printFinding(w, "  refused", f)
	}
	for _, file := range r.Files {
		if !file.Refused && !file.Destructive && len(file.Hazards) == 0 && len(file.Lint) == 0 {
			continue
		}
		var flags []string
		if file.Refused {
			flags = append(flags, "refused")
		}
		if file.Destructive {
			flags = append(flags, "destructive")
		}
		if len(flags) > 0 {
			fmt.Fprintf(w, "  %s: %s\n", sanitize(file.Name), strings.Join(flags, ", "))
		} else {
			fmt.Fprintf(w, "  %s\n", sanitize(file.Name))
		}
		for _, f := range file.Refusals {
			printFinding(w, "    refused", f)
		}
		for _, f := range file.DestructiveChanges {
			printFinding(w, "    destructive", f)
		}
		for _, f := range file.Hazards {
			printFinding(w, "    lock hazard", f)
		}
		for _, f := range file.Lint {
			printFinding(w, "    warning", f)
		}
	}
	for _, f := range r.Lint {
		printFinding(w, "  warning", f)
	}
	if r.OmittedFindings > 0 {
		fmt.Fprintf(w, "  %d more findings left out of the report\n", r.OmittedFindings)
	}
}

func printFinding(w io.Writer, label string, f compileFinding) {
	var where []string
	if f.File != "" {
		where = append(where, sanitize(f.File))
	}
	if f.Line > 0 {
		where = append(where, fmt.Sprintf("line %d", f.Line))
	}
	if f.Statement > 0 {
		where = append(where, fmt.Sprintf("statement %d", f.Statement))
	}
	loc := ""
	if len(where) > 0 {
		loc = " " + strings.Join(where, " ")
	}
	fmt.Fprintf(w, "%s%s [%s]: %s\n", label, loc, sanitize(f.Rule), sanitize(f.Message))
	// Each line on its own, unwrapped and indented four past the finding, so it can be copied as is.
	indent := label[:len(label)-len(strings.TrimLeft(label, " "))] + "    "
	for _, l := range f.Lines {
		fmt.Fprintf(w, "%s%s\n", indent, sanitize(l))
	}
	if f.OmittedLines > 0 {
		fmt.Fprintf(w, "%s%d more lines left out of the report\n", indent, f.OmittedLines)
	}
}
