package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the compile golden files")

// TestCompileGolden runs the compile entry from a JSON request to a JSON report, the way
// a subprocess does, and compares the report byte for byte. Run with -update to rewrite
// the golden files after an intended change.
func TestCompileGolden(t *testing.T) {
	for _, name := range []string{"accepted", "refused"} {
		t.Run(name, func(t *testing.T) {
			in, err := os.ReadFile(filepath.Join("testdata", "compile", name+".input.json"))
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := Compile(TypeVersioned, bytes.NewReader(in), &out); err != nil {
				t.Fatalf("Compile: %v", err)
			}
			golden := filepath.Join("testdata", "compile", name+".golden.json")
			if *update {
				if err := os.WriteFile(golden, out.Bytes(), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(out.Bytes(), want) {
				t.Errorf("report differs from %s (run go test ./schema -run TestCompileGolden -update):\n%s", golden, out.String())
			}
			var rep Report
			if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
				t.Fatalf("report is not JSON: %v", err)
			}
			if rep.Accepted != (name == "accepted") {
				t.Errorf("accepted = %v", rep.Accepted)
			}
		})
	}
}

func TestCompileAcceptsEmptySetAndHidesRefusedNames(t *testing.T) {
	var out bytes.Buffer
	if err := Compile(TypeVersioned, strings.NewReader(`{"files":{}}`), &out); err != nil || !strings.Contains(out.String(), `"accepted": true`) {
		t.Fatalf("empty set: %v\n%s", err, out.String())
	}
	rep := CompileVersioned(VersionedInput{
		Files:             map[string]string{"bad name.sql": "SELECT 1;"},
		ParentFileDigests: map[string]string{"zzz.sql": Checksum(nil)},
	})
	b, _ := json.Marshal(rep)
	if strings.Contains(string(b), "bad name") || rep.Accepted || !rep.Files[0].Refused || len(rep.Refusals) != 0 {
		t.Errorf("report = %s", b)
	}
}

func TestCompileReportHasNoNullLists(t *testing.T) {
	var out bytes.Buffer
	if err := Compile(TypeVersioned, strings.NewReader(`{"files":{"001.sql":"SELECT 1;"}}`), &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "null") {
		t.Errorf("report holds a null:\n%s", out.String())
	}
}

// compileCase is one CompileVersioned fixture for the set-level rules.
type compileCase struct {
	name     string
	parent   map[string]string // name -> content; digests are computed
	files    map[string]string
	refusals []string
	lint     []string
}

var compileCases = []compileCase{
	{
		name:  "no parent",
		files: map[string]string{"001.sql": "SELECT 1;", "002.sql": "SELECT 2;"},
	},
	{
		name:   "new file after the parent's files",
		parent: map[string]string{"001.sql": "SELECT 1;"},
		files:  map[string]string{"001.sql": "SELECT 1;", "002.sql": "SELECT 2;"},
	},
	{
		name:     "new file sorting before a parent file",
		parent:   map[string]string{"001.sql": "SELECT 1;", "003.sql": "SELECT 3;"},
		files:    map[string]string{"001.sql": "SELECT 1;", "002.sql": "SELECT 2;", "003.sql": "SELECT 3;"},
		refusals: []string{ruleOrder},
	},
	{
		name:     "published file changed",
		parent:   map[string]string{"001.sql": "SELECT 1;"},
		files:    map[string]string{"001.sql": "SELECT 1;\n"},
		refusals: []string{ruleChanged},
	},
	{
		name:   "published file removed",
		parent: map[string]string{"001.sql": "SELECT 1;", "002.sql": "SELECT 2;"},
		files:  map[string]string{"002.sql": "SELECT 2;"},
		lint:   []string{ruleRemovedFromSet},
	},
}

func TestCompileVersioned(t *testing.T) {
	for _, tc := range compileCases {
		t.Run(tc.name, func(t *testing.T) {
			in := VersionedInput{Files: tc.files, ParentFileDigests: map[string]string{}}
			for n, c := range tc.parent {
				in.ParentFileDigests[n] = Checksum([]byte(c))
			}
			rep := CompileVersioned(in)
			if ids := ruleIDs(rep.Refusals); !reflect.DeepEqual(ids, tc.refusals) {
				t.Errorf("refusals = %v, want %v", ids, tc.refusals)
			}
			if ids := ruleIDs(rep.Lint); !reflect.DeepEqual(ids, tc.lint) {
				t.Errorf("lint = %v, want %v", ids, tc.lint)
			}
			if rep.Accepted != (len(tc.refusals) == 0) {
				t.Errorf("accepted = %v", rep.Accepted)
			}
			if got, want := len(rep.Files), len(tc.files); got != want {
				t.Fatalf("files = %d, want %d", got, want)
			}
			for i, f := range rep.Files {
				if i > 0 && rep.Files[i-1].Name >= f.Name {
					t.Errorf("files out of order: %s before %s", rep.Files[i-1].Name, f.Name)
				}
				if _, published := tc.parent[f.Name]; f.New == published {
					t.Errorf("%s: new = %v", f.Name, f.New)
				}
			}
			for _, f := range append(rep.Refusals, rep.Lint...) {
				if f.File == "" || f.Message == "" {
					t.Errorf("set-level finding %+v needs a file and a message", f)
				}
			}
		})
	}
}

func TestCompileVersionedRefusedFileRejectsSet(t *testing.T) {
	rep := CompileVersioned(VersionedInput{Files: map[string]string{"001.sql": "VACUUM;"}})
	if rep.Accepted || len(rep.Refusals) != 0 || !rep.Files[0].Refused {
		t.Errorf("report = %+v", rep)
	}
}

func TestCompileVersionedLimits(t *testing.T) {
	many := map[string]string{}
	for i := 0; i <= MaxFiles; i++ {
		many[fmt.Sprintf("%05d.sql", i)] = "SELECT 1;"
	}
	big := map[string]string{}
	for i := 0; i*MaxFileBytes <= MaxTotalBytes; i++ {
		big[fmt.Sprintf("%05d.sql", i)] = strings.Repeat("-", MaxFileBytes)
	}
	for name, files := range map[string]map[string]string{"too many files": many, "too many bytes": big} {
		t.Run(name, func(t *testing.T) {
			rep := CompileVersioned(VersionedInput{Files: files})
			if rep.Accepted || len(rep.Files) != 0 || !reflect.DeepEqual(ruleIDs(rep.Refusals), []string{ruleLimits}) {
				t.Errorf("report = %+v", rep)
			}
		})
	}
}

func TestCompileVersionedBoundsFindings(t *testing.T) {
	// Every file holds many warnings; the last one also holds a refusal, which must
	// survive the cut.
	files := map[string]string{}
	for i := range 50 {
		files[fmt.Sprintf("%03d.sql", i)] = strings.Repeat("LOCK TABLE t;\nDROP TABLE u;\n", 30)
	}
	files["999.sql"] = "VACUUM;"
	rep := CompileVersioned(VersionedInput{Files: files})
	total := len(rep.Refusals) + len(rep.Lint)
	for _, f := range rep.Files {
		total += len(f.Refusals) + len(f.DestructiveChanges) + len(f.Hazards) + len(f.Lint)
	}
	if total != maxReportFindings || rep.OmittedFindings != 50*60+1-maxReportFindings {
		t.Errorf("kept %d findings, omitted %d", total, rep.OmittedFindings)
	}
	last := rep.Files[len(rep.Files)-1]
	if rep.Accepted || !last.Refused || len(last.Refusals) != 1 {
		t.Errorf("the refusal must survive the cut: %+v", last)
	}
	if !rep.Files[0].Destructive {
		t.Error("destructive flags stay exact")
	}
}

func TestCompileErrors(t *testing.T) {
	digest := Checksum(nil)
	cases := []struct {
		name, typ, in string
		want          error
	}{
		{"unsupported type", "declarative", `{"files":{}}`, ErrUnsupportedType},
		{"not JSON", TypeVersioned, `files`, ErrInvalidInput},
		{"unknown field", TypeVersioned, `{"files":{},"extra":1}`, ErrInvalidInput},
		{"trailing data", TypeVersioned, `{"files":{}} {}`, ErrInvalidInput},
		{"no files", TypeVersioned, `{"parentFileDigests":{}}`, ErrInvalidInput},
		{"bad digest", TypeVersioned, `{"files":{},"parentFileDigests":{"001.sql":"md5:00"}}`, ErrInvalidInput},
		{"upper-case digest", TypeVersioned, `{"files":{},"parentFileDigests":{"001.sql":"` + strings.ToUpper(digest) + `"}}`, ErrInvalidInput},
		{"duplicate top-level key", TypeVersioned, `{"files":{},"files":{}}`, ErrInvalidInput},
		{"key in another letter case", TypeVersioned, `{"Files":{"001.sql":"SELECT 1;"}}`, ErrInvalidInput},
		{"key in another letter case beside the real one", TypeVersioned, `{"files":{},"FILES":{"001.sql":"DROP TABLE t;"}}`, ErrInvalidInput},
		{"parent key in another letter case", TypeVersioned, `{"files":{},"parentfiledigests":{}}`, ErrInvalidInput},
		{"null file content", TypeVersioned, `{"files":{"001.sql":null}}`, ErrInvalidInput},
		{"duplicate file name", TypeVersioned, `{"files":{"001.sql":"SELECT 1;","001.sql":"DROP TABLE t;"}}`, ErrInvalidInput},
		{"duplicate parent name", TypeVersioned, `{"files":{},"parentFileDigests":{"001.sql":"` + digest + `","001.sql":"` + digest + `"}}`, ErrInvalidInput},
		{"file name over 255 bytes", TypeVersioned, `{"files":{"` + strings.Repeat("a", 3<<20) + `.sql":""}}`, ErrInvalidInput},
		{"parent name over 255 bytes", TypeVersioned, `{"files":{},"parentFileDigests":{"` + strings.Repeat("a", 252) + `.sql":"` + digest + `"}}`, ErrInvalidInput},
		{"invalid parent name", TypeVersioned, `{"files":{},"parentFileDigests":{"a b.sql":"` + digest + `"}}`, ErrInvalidInput},
		{"too large", TypeVersioned, `{"files":{"001.sql":"` + strings.Repeat("-", MaxCompileInputBytes) + `"}}`, ErrInvalidInput},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			err := Compile(tc.typ, strings.NewReader(tc.in), &out)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if out.Len() != 0 {
				t.Errorf("wrote %q on error", out.String())
			}
		})
	}
	var out bytes.Buffer
	if err := Compile(TypeVersioned, strings.NewReader(`{"files":{},"parentFileDigests":{"001.sql":"`+digest+`"}}`), &out); err != nil {
		t.Errorf("valid digest refused: %v", err)
	}
}

// TestEveryRuleExercised checks that each rule id fires in at least one table case
// above, so every rule ships with a fixture.
func TestEveryRuleExercised(t *testing.T) {
	fired := map[string]bool{ruleLimits: true} // TestCompileVersionedLimits
	for _, tc := range analyzeCases {
		for _, list := range [][]string{tc.refusals, tc.destructive, tc.hazards, tc.lint} {
			for _, r := range list {
				fired[r] = true
			}
		}
	}
	for _, tc := range compileCases {
		for _, r := range append(tc.refusals, tc.lint...) {
			fired[r] = true
		}
	}
	for _, r := range allRules {
		if !fired[r] {
			t.Errorf("rule %q has no table case", r)
		}
	}
	if len(fired) != len(allRules) {
		t.Errorf("a case names a rule missing from allRules: %v", fired)
	}
}

// TestCompileReportSizeBound builds a worst case - the most files, the longest valid
// names, every file out of order, every parent file removed and more findings than the
// report keeps - and checks the report stays within MaxReportBytes.
func TestCompileReportSizeBound(t *testing.T) {
	name := func(prefix string, i int) string {
		return fmt.Sprintf("%s%0*d.sql", prefix, maxNameBytes-len(".sql")-len(prefix), i)
	}
	req := VersionedInput{Files: map[string]string{}, ParentFileDigests: map[string]string{}}
	for i := range MaxFiles {
		req.Files[name("a", i)] = "VACUUM;LOCK t;DROP TABLE u;"
		req.ParentFileDigests[name("b", i)] = Checksum(nil)
	}
	in, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Compile(TypeVersioned, bytes.NewReader(in), &out); err != nil {
		t.Fatalf("Compile: %v", err)
	}
	var rep Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil || rep.OmittedFindings == 0 || len(rep.Refusals) == 0 {
		t.Fatalf("the case must hit the findings bound: %v, omitted %d", err, rep.OmittedFindings)
	}
	if out.Len() > MaxReportBytes {
		t.Errorf("report is %d bytes, over MaxReportBytes %d", out.Len(), MaxReportBytes)
	}
	t.Logf("worst-case report: %d bytes", out.Len())
}
