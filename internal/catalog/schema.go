package catalog

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// The limits the platform enforces on a component's schema files, mirrored so a directory that
// cannot be published is named against the local file that broke it, before anything is uploaded.
const (
	SchemaFileCountMax  = 2000
	SchemaFileBytesMax  = 2 * 1024 * 1024
	SchemaTotalBytesMax = 8 * 1024 * 1024
)

// schemaExtension is the one file shape a schema directory contributes, matched case-sensitively.
const schemaExtension = ".sql"

// SchemaDir is one component whose `schema` names a DIRECTORY of SQL files instead of carrying their
// contents. The node is the live schema object inside the definition, so Expand rewrites it in
// place: what reaches the platform is the `files` map, and `dir` never leaves this machine.
type SchemaDir struct {
	Component string
	Dir       string
	node      map[string]any
}

// SchemaDirs lists the component schemas that still name a directory. A schema that already carries
// `files` is left alone; declaring both is an error, because either precedence would silently drop
// one of them. Every other schema field passes through untouched.
func (d *Definition) SchemaDirs() ([]SchemaDir, error) {
	out := []SchemaDir{}
	components, _ := d.root["components"].([]any)
	for _, c := range components {
		component, _ := c.(map[string]any)
		if component == nil {
			continue
		}
		componentID, _ := component["id"].(string)
		schema, _ := component["schema"].(map[string]any)
		if schema == nil {
			continue
		}
		rawDir, hasDir := schema["dir"]
		if !hasDir {
			continue
		}
		// A present dir is always expanded or refused, never passed through: it is a local path,
		// and the platform has no use for one.
		dir, _ := rawDir.(string)
		if strings.TrimSpace(dir) == "" {
			return nil, fmt.Errorf("component %q: schema dir must be a non-empty path", componentID)
		}
		if _, hasFiles := schema["files"]; hasFiles {
			return nil, fmt.Errorf("component %q declares both dir and files on its schema", componentID)
		}
		out = append(out, SchemaDir{Component: componentID, Dir: dir, node: schema})
	}
	return out, nil
}

// Expand reads the directory's *.sql files and replaces `dir` with the `files` map (name -> content).
// The path resolves against baseDir, the directory of the definition file.
//
// Unlike an inline tool source, a schema directory may climb above the definition file - a
// definition kept in infra/ names the migrations its service keeps elsewhere in the same repository -
// but never out of the git work tree holding the definition: the path is resolved with symlinks
// evaluated and must land inside the nearest ancestor holding `.git` (a directory, or a file in a
// linked worktree). With no `.git` above the file there is no tree to bound the climb, so the
// strict rule applies and the directory must lie beneath the definition file.
//
// The read is flat, and entries whose names do not end in .sql (in any letter case) are skipped. An
// entry that looks like a migration but cannot be published as one is an error rather than a skip,
// because silently dropping one migration from a set is worse than refusing the set: a name ending in
// .SQL or another case variant, a name starting with a dot (an editor or OS sidecar such as
// ._0001.sql), a .sql entry that is not a regular file (a symlink, a directory), and a file holding
// invalid UTF-8 or a NUL byte.
func (s SchemaDir) Expand(baseDir string) ([]InlinedFile, error) {
	dir, err := resolveSchemaDir(baseDir, s.Dir)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	type candidate struct {
		name string
		size int64
	}
	candidates := []candidate{}
	var total int64
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(strings.ToLower(name), schemaExtension) {
			continue
		}
		if !strings.HasSuffix(name, schemaExtension) {
			return nil, fmt.Errorf("%s: a schema file name must end in lowercase %s", name, schemaExtension)
		}
		if strings.HasPrefix(name, ".") {
			return nil, fmt.Errorf("%s: a schema file name must not start with a dot", name)
		}
		if !entry.Type().IsRegular() {
			return nil, fmt.Errorf("%s: not a regular file; a schema file must be the file itself, not a directory or a link", name)
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		if info.Size() > SchemaFileBytesMax {
			return nil, fmt.Errorf("%s: %d bytes exceeds the %d byte limit for one file", name, info.Size(), SchemaFileBytesMax)
		}
		total += info.Size()
		candidates = append(candidates, candidate{name: name, size: info.Size()})
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("%s: no %s files", s.Dir, schemaExtension)
	}
	if len(candidates) > SchemaFileCountMax {
		return nil, fmt.Errorf("%s: %d files exceeds the limit of %d", s.Dir, len(candidates), SchemaFileCountMax)
	}
	if total > SchemaTotalBytesMax {
		return nil, fmt.Errorf("%s: %d bytes in total exceeds the %d byte limit", s.Dir, total, SchemaTotalBytesMax)
	}

	files := map[string]any{}
	read := make([]InlinedFile, 0, len(candidates))
	readTotal := 0
	for _, c := range candidates {
		content, err := readSchemaFile(filepath.Join(dir, c.name))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c.name, err)
		}
		if !utf8.Valid(content) {
			return nil, fmt.Errorf("%s: not valid UTF-8, so it cannot be carried in a definition", c.name)
		}
		if bytes.IndexByte(content, 0) >= 0 {
			return nil, fmt.Errorf("%s: contains a NUL byte, which SQL text cannot carry", c.name)
		}
		readTotal += len(content)
		if readTotal > SchemaTotalBytesMax {
			return nil, fmt.Errorf("%s: %d bytes in total exceeds the %d byte limit", s.Dir, readTotal, SchemaTotalBytesMax)
		}
		files[c.name] = string(content)
		read = append(read, InlinedFile{Name: c.name, Bytes: len(content)})
	}

	sort.Slice(read, func(i, j int) bool { return read[i].Name < read[j].Name })
	delete(s.node, "dir")
	s.node["files"] = files
	return read, nil
}

// readSchemaFile reads one listed schema file without trusting that the entry is still what was
// listed: it refuses to follow a symlink swapped in since (O_NOFOLLOW where the platform has it, and
// an identity check against the path everywhere), checks the open file is regular, and reads at most
// one byte past the per-file limit so a file that grew cannot be read whole.
func readSchemaFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|openNoFollow, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	linked, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !opened.Mode().IsRegular() || !linked.Mode().IsRegular() || !os.SameFile(opened, linked) {
		return nil, fmt.Errorf("changed into something other than a regular file while being read")
	}
	content, err := io.ReadAll(io.LimitReader(f, SchemaFileBytesMax+1))
	if err != nil {
		return nil, err
	}
	if len(content) > SchemaFileBytesMax {
		return nil, fmt.Errorf("more than %d bytes, the limit for one file", SchemaFileBytesMax)
	}
	return content, nil
}

// resolveSchemaDir turns a schema `dir` into the physical directory to read, refusing one that leaves
// the bound: the git work tree around the definition file, or with no work tree, the definition
// file's own directory.
func resolveSchemaDir(baseDir, dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", fmt.Errorf("schema dir is empty")
	}
	if filepath.IsAbs(dir) || strings.HasPrefix(dir, "/") {
		return "", fmt.Errorf("%s: dir must be relative to the definition file", dir)
	}
	base, err := filepath.Abs(baseDir)
	if err != nil {
		return "", err
	}
	base, err = filepath.EvalSymlinks(base)
	if err != nil {
		return "", err
	}

	root, err := workTreeRoot(base)
	if err != nil {
		return "", err
	}
	bound := root
	if root == "" {
		// No work tree: the strict inline-source rule, then the same containment check below so a
		// symlinked directory cannot reach above the file either.
		if _, err := safeRelativeDir(dir); err != nil {
			return "", err
		}
		bound = base
	}

	resolved, err := filepath.EvalSymlinks(filepath.Join(base, filepath.FromSlash(dir)))
	if err != nil {
		return "", err
	}
	if !within(bound, resolved) {
		if root == "" {
			return "", fmt.Errorf("%s: resolves to %s, outside the definition file's directory", dir, resolved)
		}
		return "", fmt.Errorf("%s: resolves to %s, outside the git work tree %s", dir, resolved, root)
	}
	return resolved, nil
}

// workTreeRoot returns the nearest directory at or above dir that holds a `.git` entry - a directory
// in a plain clone, a file in a linked worktree - or "" when there is none.
func workTreeRoot(dir string) (string, error) {
	for {
		_, err := os.Lstat(filepath.Join(dir, ".git"))
		if err == nil {
			return dir, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", nil
		}
		dir = parent
	}
}

// within reports whether path is root or lies beneath it. Both must be clean, absolute, physical paths.
func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}
