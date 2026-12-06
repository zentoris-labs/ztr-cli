package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
)

// ReportFormat is the version of the compile report's JSON shape. It changes only when
// a field changes meaning or is removed; adding a field or a rule id keeps it.
const ReportFormat = 1

const (
	// MaxCompileInputBytes bounds the JSON a compile reads: room for a maximal file set
	// even when every byte of it needs JSON escaping.
	MaxCompileInputBytes = 64 << 20
	// maxReportFindings bounds the findings in one report. Refusals are kept first.
	maxReportFindings = 1000
	// MaxReportBytes bounds the size of the report Compile writes, whatever the input:
	// at most MaxFiles file entries, each name a valid migration name of at most 255
	// bytes (a refused name is never echoed), and maxReportFindings findings of fixed
	// text. A caller capping the output can rely on this number; typical reports are a
	// few KiB.
	MaxReportBytes = 4 << 20
)

// TypeVersioned is the compile type for versioned SQL migration files.
const TypeVersioned = "versioned"

// ErrUnsupportedType is returned by Compile for a compile type it does not know.
var ErrUnsupportedType = errors.New("schema: unsupported compile type")

// ErrInvalidInput is returned by Compile when its input is not a valid compile request.
// A file set that is merely refused is not an error: it yields a report.
var ErrInvalidInput = errors.New("schema: invalid compile input")

// digestPattern matches a FileReport.Checksum value.
var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// VersionedInput is a versioned compile request: a version's complete file set and the
// checksums of the set it follows.
type VersionedInput struct {
	// Files maps each file name to its content: the version's whole set, not only the
	// files it adds.
	Files map[string]string `json:"files"`
	// ParentFileDigests maps each file name of the parent set to its checksum, as
	// FileReport.Checksum. Empty or absent when there is no parent.
	ParentFileDigests map[string]string `json:"parentFileDigests,omitempty"`
}

// Report is the result of a compile.
type Report struct {
	// Format is ReportFormat.
	Format int `json:"format"`
	// Type is the compile type, "versioned".
	Type string `json:"type"`
	// Accepted is true when nothing was refused: no file is refused and the set has no
	// refusals.
	Accepted bool `json:"accepted"`
	// Files holds one entry per file, in apply order. It is empty when the set as a whole
	// is over a limit and its files were not read.
	Files []FileReport `json:"files"`
	// Refusals are set-level refusals: a new file sorting before a parent file, a parent
	// file whose content changed, or a set over a limit. Each names its File.
	Refusals []Finding `json:"refusals"`
	// Lint are set-level warnings, such as a parent file missing from the set.
	Lint []Finding `json:"lint"`
	// OmittedFindings counts findings left out to bound the report's size. Refusals are
	// kept before any warning; Accepted and every Refused flag stay exact.
	OmittedFindings int `json:"omittedFindings"`
}

// CompileVersioned checks a versioned file set against its parent: every per-file check
// of AnalyzeFile, plus the ordering rules - a file that is not in the parent must sort
// after every parent file, and a parent file must not change. A parent file missing from
// the set is a warning. It reads nothing but its input.
func CompileVersioned(in VersionedInput) Report {
	rep := Report{Format: ReportFormat, Type: TypeVersioned, Files: []FileReport{}, Refusals: []Finding{}, Lint: []Finding{}}
	total := 0
	for _, c := range in.Files {
		total += len(c)
	}
	switch {
	case len(in.Files) > MaxFiles:
		rep.Refusals = append(rep.Refusals, Finding{Rule: ruleLimits,
			Message: fmt.Sprintf("the set has %d files; the limit is %d", len(in.Files), MaxFiles)})
		return rep
	case total > MaxTotalBytes:
		rep.Refusals = append(rep.Refusals, Finding{Rule: ruleLimits,
			Message: fmt.Sprintf("the set's files total %d bytes; the limit is %d", total, MaxTotalBytes)})
		return rep
	}

	lastParent := ""
	for name := range in.ParentFileDigests {
		lastParent = max(lastParent, name)
	}
	for _, name := range SortedNames(in.Files) {
		f := AnalyzeFile(name, []byte(in.Files[name]))
		digest, published := in.ParentFileDigests[name]
		f.New = !published
		switch {
		case f.Name == "":
			// A refused name is never echoed, so it gets no set-level finding either; the
			// file itself is already refused.
		case published && digest != f.Checksum:
			rep.Refusals = append(rep.Refusals, Finding{Rule: ruleChanged, File: name,
				Message: "the file changed after it was published; a published migration must never change - restore it and put the change in a new file"})
		case !published && name < lastParent:
			rep.Refusals = append(rep.Refusals, Finding{Rule: ruleOrder, File: name,
				Message: "the new file sorts before a file that is already published, so it would run out of order; rename it to sort after every published file"})
		}
		rep.Files = append(rep.Files, f)
	}
	for _, name := range SortedNames(in.ParentFileDigests) {
		if _, ok := in.Files[name]; !ok && displayName(name) != "" {
			rep.Lint = append(rep.Lint, Finding{Rule: ruleRemovedFromSet, File: name,
				Message: "the file was published before and is missing now; databases that applied it keep its changes"})
		}
	}

	rep.Accepted = len(rep.Refusals) == 0
	for _, f := range rep.Files {
		rep.Accepted = rep.Accepted && !f.Refused
	}
	rep.bound(maxReportFindings)
	return rep
}

// bound cuts the report's finding lists to at most limit findings in total, keeping
// refusals first, then destructive changes, hazards and lint.
func (r *Report) bound(limit int) {
	keep := func(list []Finding) []Finding {
		n := min(len(list), limit)
		limit -= n
		r.OmittedFindings += len(list) - n
		return list[:n]
	}
	r.Refusals = keep(r.Refusals)
	for i := range r.Files {
		r.Files[i].Refusals = keep(r.Files[i].Refusals)
	}
	for i := range r.Files {
		r.Files[i].DestructiveChanges = keep(r.Files[i].DestructiveChanges)
	}
	for i := range r.Files {
		r.Files[i].Hazards = keep(r.Files[i].Hazards)
	}
	for i := range r.Files {
		r.Files[i].Lint = keep(r.Files[i].Lint)
	}
	r.Lint = keep(r.Lint)
}

// checkDuplicateKeys fails when any JSON object in data repeats a key (the standard
// decoder would silently keep the last one) or the top-level object holds a key other
// than exactly "files" or "parentFileDigests".
func checkDuplicateKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	type frame struct {
		keys   map[string]bool
		object bool
		expect bool // the next token in this object is a key
	}
	var stack []frame
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidInput, err)
		}
		if n := len(stack); n > 0 && stack[n-1].object {
			top := &stack[n-1]
			if top.expect {
				if key, ok := tok.(string); ok {
					if top.keys[key] {
						return fmt.Errorf("%w: a JSON object repeats a key", ErrInvalidInput)
					}
					// encoding/json matches field names case-insensitively; the request's
					// own keys must match exactly.
					if n == 1 && key != "files" && key != "parentFileDigests" {
						return fmt.Errorf("%w: unknown key %q", ErrInvalidInput, key)
					}
					top.keys[key] = true
					top.expect = false
					continue
				}
			} else {
				top.expect = true // this token is the value
			}
		}
		switch tok {
		case json.Delim('{'):
			stack = append(stack, frame{keys: map[string]bool{}, object: true, expect: true})
		case json.Delim('['):
			stack = append(stack, frame{})
		case json.Delim('}'), json.Delim(']'):
			stack = stack[:len(stack)-1]
		}
	}
}

// Compile is the compile entry a subprocess runs: it reads one JSON request from in and
// writes one JSON Report to out. typ selects the compile; only TypeVersioned exists. The
// request is a VersionedInput:
//
//	{"files": {"<name>.sql": "<content>", ...},
//	 "parentFileDigests": {"<name>.sql": "sha256:<hex>", ...}}
//
// A refused file set is a normal outcome: the report says so (accepted false) and Compile
// returns nil. Compile returns an error, and writes nothing, only when typ is unknown
// (ErrUnsupportedType) or the request is unusable (ErrInvalidInput): not JSON, a
// repeated key, a top-level key other than exactly "files" or "parentFileDigests", a
// null file content, trailing data, more than MaxCompileInputBytes, no
// "files" object, a file name over 255 bytes, a parent file name that is not a valid
// migration name, or a parent digest that is not a checksum. It uses no network and no database.
func Compile(typ string, in io.Reader, out io.Writer) error {
	if typ != TypeVersioned {
		return fmt.Errorf("%w %q", ErrUnsupportedType, typ)
	}
	data, err := io.ReadAll(io.LimitReader(in, MaxCompileInputBytes+1))
	if err != nil {
		return fmt.Errorf("schema: read compile input: %w", err)
	}
	if len(data) > MaxCompileInputBytes {
		return fmt.Errorf("%w: more than %d bytes", ErrInvalidInput, MaxCompileInputBytes)
	}
	if err := checkDuplicateKeys(data); err != nil {
		return err
	}
	// Decoded through pointers, so a null file content is told apart from an empty file.
	var raw struct {
		Files             map[string]*string `json:"files"`
		ParentFileDigests map[string]string  `json:"parentFileDigests"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("%w: trailing data after the request", ErrInvalidInput)
	}
	if raw.Files == nil {
		return fmt.Errorf("%w: no \"files\" object", ErrInvalidInput)
	}
	req := VersionedInput{Files: make(map[string]string, len(raw.Files)), ParentFileDigests: raw.ParentFileDigests}
	for name, content := range raw.Files {
		if content == nil {
			return fmt.Errorf("%w: a file's content is null", ErrInvalidInput)
		}
		req.Files[name] = *content
	}
	for name := range req.Files {
		if len(name) > maxNameBytes {
			return fmt.Errorf("%w: a file name is longer than %d bytes", ErrInvalidInput, maxNameBytes)
		}
	}
	for _, name := range SortedNames(req.ParentFileDigests) {
		if checkName(name) != "" {
			return fmt.Errorf("%w: a parent file name is not a valid migration name", ErrInvalidInput)
		}
		if !digestPattern.MatchString(req.ParentFileDigests[name]) {
			return fmt.Errorf("%w: the parent digest of %s is not sha256:<hex>", ErrInvalidInput, name)
		}
	}
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(CompileVersioned(req)); err != nil {
		return fmt.Errorf("schema: write compile report: %w", err)
	}
	return nil
}
