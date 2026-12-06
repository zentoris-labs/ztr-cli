package catalog

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zentoris-labs/ztr-cli/schema"
)

// definitionWithSchemaDir builds a definition whose one database component reads its schema from dir.
func definitionWithSchemaDir(t *testing.T, dir string) *Definition {
	t.Helper()
	raw := `{"components": [
	  {"id": "db", "kind": "database",
	   "schema": {"type": "versioned", "dir": ` + mustJSON(t, dir) + `, "allowDrops": true},
	   "variants": [{"type": "managed"}]}
	]}`
	d, err := Decode(json.RawMessage(raw))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	return d
}

func schemaNode(t *testing.T, d *Definition) map[string]any {
	t.Helper()
	return d.Body()["components"].([]any)[0].(map[string]any)["schema"].(map[string]any)
}

// expandSchema finds the one schema dir in a definition and expands it against baseDir.
func expandSchema(t *testing.T, d *Definition, baseDir string) ([]InlinedFile, error) {
	t.Helper()
	dirs, err := d.SchemaDirs()
	if err != nil {
		t.Fatalf("SchemaDirs: %v", err)
	}
	if len(dirs) != 1 {
		t.Fatalf("SchemaDirs = %d entries, want 1", len(dirs))
	}
	return dirs[0].Expand(baseDir)
}

// noWorkTree returns a temp directory with no `.git` above it, skipping when the machine's temp
// directory happens to sit inside a work tree (the no-.git rule cannot be shown there).
func noWorkTree(t *testing.T) string {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if root, err := workTreeRoot(tmp); err != nil || root != "" {
		t.Skipf("temp directory %s is inside a work tree (%q, %v)", tmp, root, err)
	}
	return tmp
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

var oneMigration = map[string]string{"0001_init.sql": "CREATE TABLE t (id int);"}

// The climb rule: a schema dir may leave the definition's folder but not the git work tree, with
// the work tree found by `.git` as a directory or a file, and the strict rule when there is none.
func TestSchemaDirClimbRule(t *testing.T) {
	cases := []struct {
		name string
		// setup lays out tmp and returns the definition file's directory and the schema dir.
		setup   func(t *testing.T, tmp string) (baseDir, dir string)
		wantErr string
	}{
		{
			name: "climb within the work tree is accepted",
			setup: func(t *testing.T, tmp string) (string, string) {
				writeFiles(t, filepath.Join(tmp, ".git"), nil)
				writeFiles(t, filepath.Join(tmp, "services", "main", "db", "migrations"), oneMigration)
				writeFiles(t, filepath.Join(tmp, "infra"), nil)
				return filepath.Join(tmp, "infra"), "../services/main/db/migrations"
			},
		},
		{
			name: ".git as a file (a linked worktree) is accepted as the root",
			setup: func(t *testing.T, tmp string) (string, string) {
				writeFiles(t, tmp, map[string]string{".git": "gitdir: /elsewhere/.git/worktrees/x\n"})
				writeFiles(t, filepath.Join(tmp, "services", "main", "db", "migrations"), oneMigration)
				writeFiles(t, filepath.Join(tmp, "infra"), nil)
				return filepath.Join(tmp, "infra"), "../services/main/db/migrations"
			},
		},
		{
			name: "a lexical climb above the work tree is refused",
			setup: func(t *testing.T, tmp string) (string, string) {
				writeFiles(t, filepath.Join(tmp, "repo", ".git"), nil)
				writeFiles(t, filepath.Join(tmp, "outside"), oneMigration)
				writeFiles(t, filepath.Join(tmp, "repo", "infra"), nil)
				return filepath.Join(tmp, "repo", "infra"), "../../outside"
			},
			wantErr: "outside the git work tree",
		},
		{
			name: "a sibling directory sharing the root's prefix is refused",
			setup: func(t *testing.T, tmp string) (string, string) {
				writeFiles(t, filepath.Join(tmp, "repo", ".git"), nil)
				writeFiles(t, filepath.Join(tmp, "repo-other"), oneMigration)
				return filepath.Join(tmp, "repo"), "../repo-other"
			},
			wantErr: "outside the git work tree",
		},
		{
			name: "the nearest .git bounds the climb, not an outer one",
			setup: func(t *testing.T, tmp string) (string, string) {
				writeFiles(t, filepath.Join(tmp, ".git"), nil)
				writeFiles(t, filepath.Join(tmp, "outer-migrations"), oneMigration)
				writeFiles(t, filepath.Join(tmp, "inner"), map[string]string{".git": "gitdir: x\n"})
				return filepath.Join(tmp, "inner"), "../outer-migrations"
			},
			wantErr: "outside the git work tree",
		},
		{
			name: "a symlink escaping the root is refused",
			setup: func(t *testing.T, tmp string) (string, string) {
				writeFiles(t, filepath.Join(tmp, "repo", ".git"), nil)
				writeFiles(t, filepath.Join(tmp, "outside"), oneMigration)
				symlink(t, filepath.Join(tmp, "outside"), filepath.Join(tmp, "repo", "infra", "migrations"))
				return filepath.Join(tmp, "repo", "infra"), "migrations"
			},
			wantErr: "outside the git work tree",
		},
		{
			name: "a symlink that stays inside the root is accepted",
			setup: func(t *testing.T, tmp string) (string, string) {
				writeFiles(t, filepath.Join(tmp, "repo", ".git"), nil)
				writeFiles(t, filepath.Join(tmp, "repo", "services", "db"), oneMigration)
				symlink(t, filepath.Join("..", "services", "db"), filepath.Join(tmp, "repo", "infra", "migrations"))
				return filepath.Join(tmp, "repo", "infra"), "migrations"
			},
		},
		{
			name: "an absolute dir is refused",
			setup: func(t *testing.T, tmp string) (string, string) {
				writeFiles(t, filepath.Join(tmp, ".git"), nil)
				writeFiles(t, filepath.Join(tmp, "db"), oneMigration)
				return tmp, filepath.Join(tmp, "db")
			},
			wantErr: "must be relative",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			baseDir, dir := tc.setup(t, tmp)
			d := definitionWithSchemaDir(t, dir)
			files, err := expandSchema(t, d, baseDir)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				if _, ok := schemaNode(t, d)["dir"]; !ok {
					t.Error("a refused expansion rewrote the definition")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(files) != 1 || files[0].Name != "0001_init.sql" {
				t.Errorf("files = %v, want 0001_init.sql", files)
			}
		})
	}
}

// With no `.git` above the definition there is no work tree to bound a climb, so the strict inline
// rule holds: the directory must lie beneath the definition file, by path and after symlinks.
func TestSchemaDirWithoutAWorkTreeKeepsTheStrictRule(t *testing.T) {
	cases := []struct {
		name    string
		setup   func(t *testing.T, tmp string) (baseDir, dir string)
		wantErr string
	}{
		{
			name: "beneath the definition is accepted",
			setup: func(t *testing.T, tmp string) (string, string) {
				writeFiles(t, filepath.Join(tmp, "infra", "db"), oneMigration)
				return filepath.Join(tmp, "infra"), "db"
			},
		},
		{
			name: "a climb is refused",
			setup: func(t *testing.T, tmp string) (string, string) {
				writeFiles(t, filepath.Join(tmp, "db"), oneMigration)
				writeFiles(t, filepath.Join(tmp, "infra"), nil)
				return filepath.Join(tmp, "infra"), "../db"
			},
			wantErr: "must not climb",
		},
		{
			name: "a symlink pointing above the definition is refused",
			setup: func(t *testing.T, tmp string) (string, string) {
				writeFiles(t, filepath.Join(tmp, "db"), oneMigration)
				symlink(t, filepath.Join(tmp, "db"), filepath.Join(tmp, "infra", "db"))
				return filepath.Join(tmp, "infra"), "db"
			},
			wantErr: "outside the definition file's directory",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			baseDir, dir := tc.setup(t, noWorkTree(t))
			_, err := expandSchema(t, definitionWithSchemaDir(t, dir), baseDir)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// Expand replaces dir with a name -> content map of the flat *.sql files, and leaves every other
// schema field alone.
func TestSchemaDirExpandsIntoFiles(t *testing.T) {
	base := t.TempDir()
	writeFiles(t, filepath.Join(base, ".git"), nil)
	writeFiles(t, filepath.Join(base, "db"), map[string]string{
		"0002_b.sql": "SELECT 2;",
		"0001_a.sql": "SELECT 1;",
		"README.md":  "not a migration",
		"notes.txt":  "not a migration either",
	})
	writeFiles(t, filepath.Join(base, "db", "nested"), map[string]string{"0003_c.sql": "not descended into"})

	d := definitionWithSchemaDir(t, "db")
	files, err := expandSchema(t, d, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || files[0].Name != "0001_a.sql" || files[1].Name != "0002_b.sql" {
		t.Fatalf("files = %v, want 0001_a.sql and 0002_b.sql in name order", files)
	}
	node := schemaNode(t, d)
	if _, ok := node["dir"]; ok {
		t.Error("dir is still in the schema")
	}
	got, _ := node["files"].(map[string]any)
	if len(got) != 2 || got["0001_a.sql"] != "SELECT 1;" || got["0002_b.sql"] != "SELECT 2;" {
		t.Errorf("files = %v", got)
	}
	if node["type"] != "versioned" || node["allowDrops"] != true {
		t.Errorf("schema %v lost a field it should pass through", node)
	}
}

func TestSchemaDirsRefusesDirAndFilesTogether(t *testing.T) {
	d, err := Decode(json.RawMessage(`{"components": [
	  {"id": "db", "schema": {"type": "versioned", "dir": "db", "files": {"a.sql": "x"}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.SchemaDirs(); err == nil || !strings.Contains(err.Error(), "both dir and files") {
		t.Fatalf("err = %v, want both dir and files refused", err)
	}
}

func TestSchemaDirsLeavesFilesAndJobSchemasAlone(t *testing.T) {
	d, err := Decode(json.RawMessage(`{"components": [
	  {"id": "a", "schema": {"type": "versioned", "files": {"a.sql": "x"}}},
	  {"id": "b", "schema": {"type": "job", "job": "migrate"}},
	  {"id": "c"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	dirs, err := d.SchemaDirs()
	if err != nil || len(dirs) != 0 {
		t.Fatalf("SchemaDirs = %v, %v; want none", dirs, err)
	}
}

// Each file-level rule and size limit refuses the whole directory, and the maximum itself is accepted.
func TestSchemaDirFileRulesAndLimits(t *testing.T) {
	big := func(n int) string { return strings.Repeat("x", n) }
	cases := []struct {
		name    string
		setup   func(t *testing.T, dir string)
		wantErr string
	}{
		{
			name: "the file count limit is accepted",
			setup: func(t *testing.T, dir string) {
				files := map[string]string{}
				for i := 0; i < schema.MaxFiles; i++ {
					files[fmt.Sprintf("%05d.sql", i)] = ";"
				}
				writeFiles(t, dir, files)
			},
		},
		{
			name: "one file over the count limit is refused",
			setup: func(t *testing.T, dir string) {
				files := map[string]string{}
				for i := 0; i <= schema.MaxFiles; i++ {
					files[fmt.Sprintf("%05d.sql", i)] = ";"
				}
				writeFiles(t, dir, files)
			},
			wantErr: fmt.Sprintf("%d files exceeds the limit of %d", schema.MaxFiles+1, schema.MaxFiles),
		},
		{
			name: "a file at the per-file limit is accepted",
			setup: func(t *testing.T, dir string) {
				writeFiles(t, dir, map[string]string{"0001.sql": big(schema.MaxFileBytes)})
			},
		},
		{
			name: "a file over the per-file limit is refused",
			setup: func(t *testing.T, dir string) {
				writeFiles(t, dir, map[string]string{"0001.sql": big(schema.MaxFileBytes + 1)})
			},
			wantErr: "0001.sql: 2097153 bytes exceeds the 2097152 byte limit for one file",
		},
		{
			name: "the total limit is accepted",
			setup: func(t *testing.T, dir string) {
				writeFiles(t, dir, map[string]string{
					"1.sql": big(schema.MaxFileBytes), "2.sql": big(schema.MaxFileBytes),
					"3.sql": big(schema.MaxFileBytes), "4.sql": big(schema.MaxFileBytes),
				})
			},
		},
		{
			name: "over the total limit is refused",
			setup: func(t *testing.T, dir string) {
				writeFiles(t, dir, map[string]string{
					"1.sql": big(schema.MaxFileBytes), "2.sql": big(schema.MaxFileBytes),
					"3.sql": big(schema.MaxFileBytes), "4.sql": big(schema.MaxFileBytes), "5.sql": ";",
				})
			},
			wantErr: "8388609 bytes in total exceeds the 8388608 byte limit",
		},
		{
			name: "invalid UTF-8 is refused",
			setup: func(t *testing.T, dir string) {
				writeFiles(t, dir, map[string]string{"0001.sql": "SELECT '\xff';"})
			},
			wantErr: "0001.sql: not valid UTF-8",
		},
		{
			name: "a symlinked .sql file is refused rather than skipped",
			setup: func(t *testing.T, dir string) {
				writeFiles(t, dir, map[string]string{"0001.sql": ";", "real.txt": ";"})
				symlink(t, "real.txt", filepath.Join(dir, "0002.sql"))
			},
			wantErr: "0002.sql: not a regular file",
		},
		{
			name: "a directory named *.sql is refused rather than skipped",
			setup: func(t *testing.T, dir string) {
				writeFiles(t, dir, map[string]string{"0001.sql": ";"})
				writeFiles(t, filepath.Join(dir, "0002.sql"), map[string]string{"x.sql": ";"})
			},
			wantErr: "0002.sql: not a regular file",
		},
		{
			name: "a name ending in .SQL is refused rather than skipped",
			setup: func(t *testing.T, dir string) {
				writeFiles(t, dir, map[string]string{"0001.sql": ";", "0005.SQL": ";"})
			},
			wantErr: "0005.SQL: a schema file name must end in lowercase .sql",
		},
		{
			name: "a mixed-case .Sql suffix is refused",
			setup: func(t *testing.T, dir string) {
				writeFiles(t, dir, map[string]string{"0001.Sql": ";"})
			},
			wantErr: "0001.Sql: a schema file name must end in lowercase .sql",
		},
		{
			name: "a dot-name is refused rather than skipped",
			setup: func(t *testing.T, dir string) {
				writeFiles(t, dir, map[string]string{"0001.sql": ";", "._0001.sql": ";"})
			},
			wantErr: "._0001.sql: a schema file name must not start with a dot",
		},
		{
			name: "a NUL byte is refused",
			setup: func(t *testing.T, dir string) {
				writeFiles(t, dir, map[string]string{"0001.sql": "SELECT 1;\x00"})
			},
			wantErr: "0001.sql: contains a NUL byte",
		},
		{
			name: "a directory with no .sql files is refused",
			setup: func(t *testing.T, dir string) {
				writeFiles(t, dir, map[string]string{"README.md": "x"})
			},
			wantErr: "no .sql files",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			writeFiles(t, filepath.Join(base, ".git"), nil)
			tc.setup(t, filepath.Join(base, "db"))
			d := definitionWithSchemaDir(t, "db")
			_, err := expandSchema(t, d, base)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if _, ok := schemaNode(t, d)["dir"]; !ok {
				t.Error("a refused expansion rewrote the definition")
			}
		})
	}
}

// A present dir is never passed through: one that is empty or not a string is refused.
func TestSchemaDirsRefusesAnUnusableDir(t *testing.T) {
	for _, dir := range []string{`""`, `"  "`, `42`, `null`, `["db"]`} {
		t.Run(dir, func(t *testing.T) {
			d, err := Decode(json.RawMessage(`{"components": [{"id": "db", "schema": {"type": "versioned", "dir": ` + dir + `}}]}`))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := d.SchemaDirs(); err == nil || !strings.Contains(err.Error(), "schema dir must be a non-empty path") {
				t.Fatalf("err = %v, want the dir refused", err)
			}
		})
	}
}

// readSchemaFile re-checks what it opens rather than trusting the directory listing: a path that has
// become a symlink since, or a file that has grown past the limit, is refused.
func TestReadSchemaFileRechecksTheOpenFile(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"target.txt": "SELECT 1;",
		"big.sql":    strings.Repeat("x", schema.MaxFileBytes+1),
		"ok.sql":     "SELECT 1;",
	})
	symlink(t, "target.txt", filepath.Join(dir, "link.sql"))

	if _, err := readSchemaFile(filepath.Join(dir, "link.sql")); err == nil {
		t.Error("a symlink was followed")
	}
	if _, err := readSchemaFile(filepath.Join(dir, "big.sql")); err == nil || !strings.Contains(err.Error(), "the limit for one file") {
		t.Errorf("err = %v, want an oversized file refused", err)
	}
	if content, err := readSchemaFile(filepath.Join(dir, "ok.sql")); err != nil || string(content) != "SELECT 1;" {
		t.Errorf("readSchemaFile = %q, %v", content, err)
	}
}
