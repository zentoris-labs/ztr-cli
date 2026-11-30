package schema

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Limits on a versioned file set. A file or set beyond them is refused.
const (
	// MaxFiles is the largest number of files in one set.
	MaxFiles = 2000
	// MaxFileBytes is the largest size of one file.
	MaxFileBytes = 2 << 20
	// MaxTotalBytes is the largest combined size of a set's files.
	MaxTotalBytes = 8 << 20
)

// maxNameBytes bounds a file name.
const maxNameBytes = 255

// directive matches a comment that looks like a txmode directive, to warn about one that
// the header rule (readHeader) does not count.
var directive = regexp.MustCompile(`^--\s*(?:zentoris|atlas):txmode\b\s*(.*?)\s*$`)

// Checksum returns the checksum of a migration file's content: "sha256:" and the
// lower-case hex SHA-256 of the exact bytes, with no newline or encoding normalization.
func Checksum(content []byte) string {
	sum := sha256.Sum256(content)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Finding is one rule hit in a compile report.
type Finding struct {
	// Rule is the stable id of the rule that fired.
	Rule string `json:"rule"`
	// File names the file a set-level finding is about; it is omitted inside a file's
	// own lists.
	File string `json:"file,omitempty"`
	// Statement is the 1-based index of the statement in its file; omitted when the
	// finding is about the whole file.
	Statement int `json:"statement,omitempty"`
	// Line is the 1-based line the statement or construct starts on; omitted when the
	// finding is about the whole file.
	Line int `json:"line,omitempty"`
	// Message explains the finding and, for a refusal, how to fix it. It never quotes
	// the file's SQL.
	Message string `json:"message"`
}

// FileReport is what the compile found in one migration file.
type FileReport struct {
	// Name is the file name, for example "20260101120000_create_users.sql".
	Name string `json:"name"`
	// Checksum is Checksum of the file's content.
	Checksum string `json:"checksum"`
	// New is true when the file is not in the parent set.
	New bool `json:"new"`
	// Transactional is false when the file's header carries the txmode none directive.
	Transactional bool `json:"transactional"`
	// Statements is the number of statements in the file.
	Statements int `json:"statements"`
	// Refused is true when the file has at least one refusal. It stays true when the
	// refusal list itself was cut short to bound the report.
	Refused bool `json:"refused"`
	// Destructive is true when at least one statement deletes or may rewrite data.
	Destructive bool `json:"destructive"`
	// Refusals are the reasons the file cannot be accepted as written.
	Refusals []Finding `json:"refusals"`
	// DestructiveChanges are the statements that make the file destructive.
	DestructiveChanges []Finding `json:"destructiveChanges"`
	// Hazards are lock hazards: statements that can block the application while they
	// run. They are warnings.
	Hazards []Finding `json:"hazards"`
	// Lint are other warnings.
	Lint []Finding `json:"lint"`
}

// Migration is a parsed migration file, ready to apply.
type Migration struct {
	Name          string
	Checksum      string
	Transactional bool
	Statements    []Statement
}

// ParseMigration parses one migration file. It fails when the file would be refused by
// the compile checks (see AnalyzeFile), naming the first refusal.
func ParseMigration(name string, content []byte) (Migration, error) {
	rep, stmts := analyzeFile(name, content)
	if rep.Refused {
		return Migration{}, fmt.Errorf("schema: %s: refused: %s", cmp.Or(rep.Name, "migration file"), rep.Refusals[0].Message)
	}
	return Migration{Name: name, Checksum: rep.Checksum, Transactional: rep.Transactional, Statements: stmts}, nil
}

// AnalyzeFile runs every per-file check on one migration file: its name, size and
// encoding, the transaction-mode directive, statement splitting, the refusal of
// statements that cannot run in a transaction in a transactional file, destructive
// classification, lock hazards and, in a txmode none file, re-runnability.
//
// The result's New field is false; only a set compile knows the parent.
func AnalyzeFile(name string, content []byte) FileReport {
	rep, _ := analyzeFile(name, content)
	return rep
}

func analyzeFile(name string, content []byte) (FileReport, []Statement) {
	rep := FileReport{
		Name:               displayName(name),
		Checksum:           Checksum(content),
		Transactional:      true,
		Refusals:           []Finding{},
		DestructiveChanges: []Finding{},
		Hazards:            []Finding{},
		Lint:               []Finding{},
	}
	refuse := func(f Finding) {
		rep.Refusals = append(rep.Refusals, f)
		rep.Refused = true
	}
	if msg := checkName(name); msg != "" {
		refuse(Finding{Rule: ruleFileName, Message: msg})
	}
	if len(content) > MaxFileBytes {
		refuse(Finding{Rule: ruleFileTooLarge, Message: fmt.Sprintf("the file is %d bytes; the limit is %d", len(content), MaxFileBytes)})
		return rep, nil
	}
	if !utf8.Valid(content) || strings.IndexByte(string(content), 0) >= 0 {
		refuse(Finding{Rule: ruleFileContent, Message: "the file must be UTF-8 text without NUL bytes"})
		return rep, nil
	}
	src := string(content)
	hdr := readHeader(src)
	rep.Transactional = !hdr.nonTx
	for _, f := range hdr.refusals {
		refuse(f)
	}
	toks, comments, err := lex(src)
	if err != nil {
		var se *syntaxError
		if errors.As(err, &se) {
			refuse(Finding{Rule: ruleSyntax, Line: se.line, Message: se.msg})
		}
		return rep, nil
	}
	for _, c := range comments {
		if directive.MatchString(c.text) && !hdr.directiveLines[c.line] {
			rep.Lint = append(rep.Lint, Finding{Rule: ruleDirectivePlace, Line: c.line,
				Message: "a txmode directive only counts in the header - the blank and -- comment lines before anything else, a block comment included; this one is ignored"})
		}
	}

	stmts, err := splitTokens(src, toks)
	if err != nil {
		var se *syntaxError
		if errors.As(err, &se) {
			refuse(Finding{Rule: ruleSyntax, Line: se.line, Message: se.msg})
		}
		return rep, nil
	}
	rep.Statements = len(stmts)
	if len(stmts) == 0 {
		rep.Lint = append(rep.Lint, Finding{Rule: ruleEmptyFile, Message: "the file holds no statements"})
	}
	created := map[string]bool{}
	labels := map[string]int{} // enum labels added earlier in a transactional file -> statement
	for k, s := range stmts {
		at := func(rule, msg string) Finding {
			return Finding{Rule: rule, Statement: k + 1, Line: s.Line, Message: msg}
		}
		if what := transactionControl(s.tokens); what != "" {
			refuse(at(ruleTxControl, what+" controls the transaction, which the migration runner owns; remove it (a transactional file already runs in one transaction; use -- zentoris:txmode none to run without one)"))
		}
		if what := nonTransactional(s.tokens); what != "" && rep.Transactional {
			refuse(at(ruleNonTransactional, what+" cannot run inside a transaction; add -- zentoris:txmode none as the file's first line, or move the statement to its own file with that line"))
		}
		if !rep.Transactional {
			what := sessionSetting(s.tokens)
			if what == "" && setsSessionConfig(s.tokens) {
				what = "set_config(..., false)"
			}
			if what != "" {
				refuse(at(ruleSessionSetting, what+" changes the session, but in a txmode none file every statement starts in a fresh session; schema-qualify names instead"))
			}
		}
		if rule, msg := unsupportedStatement(s.tokens); rule != "" {
			refuse(at(rule, msg))
		}
		if rep.Transactional {
			// A string equal to a label added earlier in the same transactional file may
			// be a use of it, which fails until the ADD VALUE commits. It may also be
			// an unrelated string, so this only warns; another ADD VALUE (one naming the
			// label in BEFORE or AFTER) is never a use.
			label := addedEnumLabel(s.tokens)
			if label == nil {
				for _, used := range stringsIn(s.tokens, labels) {
					rep.Lint = append(rep.Lint, at(ruleEnumValueUsed, fmt.Sprintf("this statement may use the enum label added by statement %d of the same transactional file; PostgreSQL refuses to use a new label before the ADD VALUE commits - if it is a use, move the ADD VALUE to an earlier file or add -- zentoris:txmode none to this file", labels[used])))
					delete(labels, used)
				}
			} else {
				labels[*label] = k + 1
			}
		}
		if words(s.tokens).up(0) == "DO" {
			rep.Lint = append(rep.Lint, at(ruleOpaqueBody, "the body of a DO block is not checked: none of these rules sees what it runs"))
		}
		for _, f := range destructive(s.tokens) {
			rep.DestructiveChanges = append(rep.DestructiveChanges, at(f.rule, f.msg))
			rep.Destructive = true
		}
		for _, f := range hazards(s.tokens, created) {
			rep.Hazards = append(rep.Hazards, at(f.rule, f.msg))
		}
		if !rep.Transactional && createsTempTable(s.tokens) {
			rep.Lint = append(rep.Lint, at(ruleTempTable, "every unit of a txmode none file starts in a fresh session; a temp table does not reach the next statement that runs alone or the next group of statements"))
		}
		if !rep.Transactional {
			if why := notRerunnable(s.tokens); why != "" {
				rep.Lint = append(rep.Lint, at(ruleNotRerunnable, why+"; in a txmode none file a statement runs again when the file is retried after a failure"))
			}
		}
		if t := createdTable(s.tokens); t != "" {
			created[t] = true
		}
	}
	return rep, stmts
}

// namePattern is the shape of a migration file name. Together with maxNameBytes it is
// the same rule the platform applies, so a name accepted here is accepted there.
var namePattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*\.sql$`)

// checkName explains why a file name is not a valid migration name, or returns "". The
// explanation never quotes the name.
func checkName(name string) string {
	if len(name) > maxNameBytes || !namePattern.MatchString(name) {
		return fmt.Sprintf("a migration file name must match %s and be at most %d bytes", namePattern, maxNameBytes)
	}
	return ""
}

// displayName returns name when it is a valid migration name and "" otherwise, so a
// report never echoes a name that was refused.
func displayName(name string) string {
	if checkName(name) != "" {
		return ""
	}
	return name
}

// header is what the header of a migration file says.
type header struct {
	nonTx          bool
	directiveLines map[int]bool // lines that hold a txmode directive the header counts
	refusals       []Finding
}

// readHeader reads a file's header: after one leading byte order mark, its leading lines
// that are blank or (after trimming whitespace) start with --. The first other line ends
// it, so a block comment ends it too. A header line whose words after the -- are
// "zentoris:txmode none" or "atlas:txmode none" opts the file out of the transaction; any
// other txmode value is refused. A header holding non-ASCII whitespace or a second byte
// order mark is refused, because readers disagree on what such a line says.
func readHeader(src string) header {
	h := header{directiveLines: map[int]bool{}}
	src = strings.TrimPrefix(src, "\ufeff")
	if strings.HasPrefix(src, "\ufeff") {
		h.refusals = append(h.refusals, Finding{Rule: ruleHeaderChar, Line: 1,
			Message: "the file starts with two byte order marks; remove them"})
	}
	for line := 1; ; line++ {
		raw, rest, more := strings.Cut(src, "\n")
		src = rest
		trimmed := strings.TrimSpace(raw)
		isHeader := trimmed == "" || strings.HasPrefix(trimmed, "--")
		checked := raw
		if !isHeader {
			checked = raw[:len(raw)-len(strings.TrimLeftFunc(raw, unicode.IsSpace))]
		}
		if strings.IndexFunc(checked, func(r rune) bool { return (r > 0x7f && unicode.IsSpace(r)) || r == '\ufeff' }) >= 0 {
			h.refusals = append(h.refusals, Finding{Rule: ruleHeaderChar, Line: line,
				Message: "the file's header holds non-ASCII whitespace or a byte order mark; use plain spaces"})
		}
		if !isHeader {
			return h
		}
		if words := strings.Fields(strings.TrimPrefix(trimmed, "--")); len(words) > 0 &&
			(words[0] == "zentoris:txmode" || words[0] == "atlas:txmode") {
			h.directiveLines[line] = true
			if len(words) == 2 && words[1] == "none" {
				h.nonTx = true
			} else {
				h.refusals = append(h.refusals, Finding{Rule: ruleTxmodeValue, Line: line,
					Message: "the only supported txmode is none: write -- zentoris:txmode none, or remove the line"})
			}
		}
		if !more {
			return h
		}
	}
}

// ReadDir reads the migration files of a directory: every regular file directly inside
// dir whose name ends in .sql (subdirectories are not read). Other files are ignored.
// It fails, rather than skip a migration silently, on a *.sql entry that is not a
// regular file, on a name ending in .sql in any letter case that is not a valid
// migration name, and on a file over MaxFileBytes. Names map to contents; apply order
// is SortedNames.
func ReadDir(dir string) (map[string][]byte, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("schema: read migrations: %w", err)
	}
	files := map[string][]byte{}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(strings.ToLower(name), ".sql") {
			continue
		}
		if msg := checkName(name); msg != "" {
			return nil, fmt.Errorf("schema: read migrations: %q: %s", name, msg)
		}
		if !e.Type().IsRegular() {
			return nil, fmt.Errorf("schema: read migrations: %s is not a regular file", name)
		}
		b, err := readLimited(filepath.Join(dir, name))
		if err != nil {
			return nil, fmt.Errorf("schema: read migrations: %w", err)
		}
		files[name] = b
	}
	return files, nil
}

// readLimited reads a file of at most MaxFileBytes.
func readLimited(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, MaxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > MaxFileBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", filepath.Base(path), MaxFileBytes)
	}
	return b, nil
}

// SortedNames returns the keys of a file set in apply order: byte-wise ascending file
// name.
func SortedNames[V any](files map[string]V) []string {
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
