package commands

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// definitionFixture is one service with one templated image, which is the whole shape publish
// handles: read the file, resolve the image, POST the version.
const definitionFixture = `{
  "name": "leaf",
  "definition": {"components": [
    {"id": "api", "variants": [{"type": "container", "image": "ghcr.io/o/leaf:${commit}"}]}
  ]}
}`

func writeFixture(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestServicePublishOneService(t *testing.T) {
	var (
		publishedTo string
		publishBody string
		resolved    []string
	)
	d, _ := apiDeps(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/container-registry/resolve-image":
			b, _ := io.ReadAll(r.Body)
			resolved = append(resolved, string(b))
			io.WriteString(w, `{"digest":"sha256:deadbeef"}`)

		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/versions"):
			publishedTo = r.URL.Path
			b, _ := io.ReadAll(r.Body)
			publishBody = string(b)
			io.WriteString(w, `{"id":"ver-1","track":"v1","versionNumber":7}`)

		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	file := writeFixture(t, "leaf.json", definitionFixture)
	out, progress, err := runSplit(t, newServicePublishCmd(d),
		"-f", file, "--service-id", "svc_1", "--var", "commit=abc123")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"pinned ghcr.io/o/leaf:${commit} -> sha256:deadbeef", "published leaf v1-7"} {
		if !strings.Contains(progress, want) {
			t.Errorf("progress %q missing %q", progress, want)
		}
	}

	// The id the caller gave is the publish target, with no lookup in between.
	if publishedTo != "/api/services/svc_1/versions" {
		t.Errorf("published to %q, want the id passed on the command line", publishedTo)
	}
	if !strings.Contains(resolved[0], `"image":"ghcr.io/o/leaf:${commit}"`) {
		t.Errorf("resolve body %q, want the templated image sent as written", resolved[0])
	}
	if !strings.Contains(resolved[0], `"commit":"abc123"`) {
		t.Errorf("resolve body %q, want the --var forwarded for substitution", resolved[0])
	}
	if !strings.Contains(publishBody, `"digest":"sha256:deadbeef"`) {
		t.Errorf("declaration %q, want the resolved digest stamped", publishBody)
	}
	if !strings.Contains(publishBody, `"image":"ghcr.io/o/leaf:${commit}"`) {
		t.Errorf("declaration %q, want the ${commit} form kept for publish to substitute", publishBody)
	}
	if !strings.Contains(publishBody, `"variables":{"commit":"abc123"}`) {
		t.Errorf("request %q, want the variables forwarded to publish", publishBody)
	}

	var summary publishedVersion
	if err := json.Unmarshal([]byte(out), &summary); err != nil {
		t.Fatalf("output %q is not the JSON summary: %v", out, err)
	}
	if summary.Service != "leaf" || summary.ServiceID != "svc_1" || summary.VersionNumber != 7 {
		t.Fatalf("summary = %+v", summary)
	}
}

// Nothing in a definition is rewritten on the way out: a ${...} the platform owns has to arrive
// at the platform intact, because the CLI cannot know what it means.
func TestServicePublishLeavesPlaceholdersAlone(t *testing.T) {
	var publishBody string
	d, _ := apiDeps(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/versions") {
			publishBody = string(b)
			io.WriteString(w, `{"id":"ver-1","track":"v1","versionNumber":1}`)
			return
		}
		io.WriteString(w, `{"digest":"sha256:aa"}`)
	})
	file := writeFixture(t, "app.json", `{"name":"app","definition":{"components":[
		{"id":"api","variants":[{"type":"container","image":"repo@sha256:bb","env":{"URL":"${auth_base_url}"}}]}
	]}}`)
	if _, err := run1(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(publishBody, `"URL":"${auth_base_url}"`) {
		t.Errorf("declaration %q, want the deploy-time reference passed through untouched", publishBody)
	}
}

func TestServicePublishDryRunWritesNothing(t *testing.T) {
	d, _ := apiDeps(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("dry run sent %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	})
	file := writeFixture(t, "leaf.json", definitionFixture)
	out, err := run1(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1", "--dry-run")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"DRY RUN", "publish leaf", "/services/svc_1/versions"} {
		if !strings.Contains(out, want) {
			t.Errorf("dry-run output %q missing %q", out, want)
		}
	}
}

func TestServicePublishRejectsABadFile(t *testing.T) {
	cases := map[string]struct{ content, want string }{
		"nameless":       {`{"definition":{}}`, "has no name"},
		"definitionless": {`{"name":"a"}`, "has no definition"},
		"not json":       {`{`, "parse definition file"},
		"not an object":  {`[]`, "parse definition file"},
		"old envelope":   {`{"services":[{"name":"a","definition":{}}]}`, "removed `services` envelope"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			file := writeFixture(t, "bad.json", tc.content)
			_, err := run1(t, newServicePublishCmd(&deps{}), "-f", file, "--service-id", "svc_1")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// An infrastructure component's OpenTofu code lives beside the definition as real files. Publishing
// reads them from the DEFINITION FILE's directory - never the working directory - and sends their
// contents, so what the platform stores is the same inline source it has always stored.
func TestServicePublishInlinesOpenTofuFilesFromDisk(t *testing.T) {
	var publishBody string
	d, _ := apiDeps(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		publishBody = string(b)
		io.WriteString(w, `{"id":"ver-1","track":"v1","versionNumber":1}`)
	})

	home := t.TempDir()
	file := filepath.Join(home, "leaf.json")
	if err := os.WriteFile(file, []byte(`{"name":"leaf","definition":{"components":[
	  {"id":"federation","variants":[{"type":"managed","tool":{"type":"opentofu",
	    "source":{"type":"inline","dir":"federation"}}}]}
	]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(home, "federation"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "federation", "main.tf"), []byte(`resource "x" "y" {}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Run from somewhere else entirely: a relative dir is relative to the file, not to the shell.
	t.Chdir(t.TempDir())

	_, progress, err := runSplit(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(progress, "inlined federation from federation (1 files, 19 bytes)") {
		t.Errorf("progress %q does not name what it published", progress)
	}
	if !strings.Contains(publishBody, `"files":{"main.tf":"resource \"x\" \"y\" {}"}`) {
		t.Errorf("declaration %q, want the file contents inlined", publishBody)
	}
	if strings.Contains(publishBody, `"dir"`) {
		t.Errorf("declaration %q leaked a local path to the platform", publishBody)
	}
}

// A database component's schema names its migrations by directory, which may climb out of the
// definition's folder within the git work tree. Publish sends the .sql contents as schema.files,
// never the local path, and leaves the schema's other fields as written.
func TestServicePublishExpandsSchemaDir(t *testing.T) {
	var publishBody []byte
	d, _ := apiDeps(t, func(w http.ResponseWriter, r *http.Request) {
		publishBody, _ = io.ReadAll(r.Body)
		io.WriteString(w, `{"id":"ver-1","track":"v1","versionNumber":1}`)
	})

	repo := t.TempDir()
	migrations := filepath.Join(repo, "services", "leaf", "db", "migrations")
	for _, dir := range []string{filepath.Join(repo, ".git"), filepath.Join(repo, "infra"), migrations} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range map[string]string{
		"0001_init.sql": "CREATE TABLE t (id int);\n",
		"0002_more.sql": "ALTER TABLE t ADD COLUMN n text;\n",
		"README.md":     "skipped",
	} {
		if err := os.WriteFile(filepath.Join(migrations, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(repo, "infra", "leaf.json")
	if err := os.WriteFile(file, []byte(`{"name":"leaf","definition":{"components":[
	  {"id":"db","kind":"database","schema":{"type":"versioned","dir":"../services/leaf/db/migrations",
	    "adopt":{"tool":"dbup","table":"public.leaf_schemaversions"}},
	   "variants":[{"type":"managed"}]}
	]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())

	_, progress, err := runSplit(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(progress, "inlined schema of db from ../services/leaf/db/migrations (2 files, 58 bytes)") {
		t.Errorf("progress %q does not name what it published", progress)
	}

	var body struct {
		Declaration struct {
			Components []struct {
				Schema map[string]any `json:"schema"`
			} `json:"components"`
		} `json:"declaration"`
	}
	if err := json.Unmarshal(publishBody, &body); err != nil {
		t.Fatalf("decode %s: %v", publishBody, err)
	}
	schema := body.Declaration.Components[0].Schema
	if _, ok := schema["dir"]; ok {
		t.Errorf("schema %v leaked a local path to the platform", schema)
	}
	files, _ := schema["files"].(map[string]any)
	want := map[string]any{
		"0001_init.sql": "CREATE TABLE t (id int);\n",
		"0002_more.sql": "ALTER TABLE t ADD COLUMN n text;\n",
	}
	if len(files) != len(want) {
		t.Fatalf("schema.files = %v, want %v", files, want)
	}
	for name, content := range want {
		if files[name] != content {
			t.Errorf("schema.files[%q] = %q, want %q", name, files[name], content)
		}
	}
	if schema["type"] != "versioned" {
		t.Errorf("schema.type = %v, want versioned", schema["type"])
	}
	adopt, _ := schema["adopt"].(map[string]any)
	if adopt["tool"] != "dbup" || adopt["table"] != "public.leaf_schemaversions" {
		t.Errorf("schema.adopt = %v, want it passed through untouched", schema["adopt"])
	}
}

// The expansion happens before anything touches the network, so a dry run proves the local files
// too - and a directory that cannot be published fails without a request being made.
func TestServicePublishDryRunReportsInlinedFiles(t *testing.T) {
	d, _ := apiDeps(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("dry run sent %s %s", r.Method, r.URL.Path)
	})

	home := t.TempDir()
	file := filepath.Join(home, "leaf.json")
	if err := os.WriteFile(file, []byte(`{"name":"leaf","definition":{"components":[
	  {"id":"federation","variants":[{"type":"managed","tool":{"type":"opentofu",
	    "source":{"type":"inline","dir":"missing"}}}]}
	]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := run1(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1", "--dry-run"); err == nil ||
		!strings.Contains(err.Error(), `component "federation"`) {
		t.Fatalf("err = %v, want the component named", err)
	}

	if err := os.Mkdir(filepath.Join(home, "missing"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "missing", "main.tf"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := run1(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1", "--dry-run")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"inlined federation from missing", "main.tf (2 bytes)"} {
		if !strings.Contains(out, want) {
			t.Errorf("dry-run output %q missing %q", out, want)
		}
	}
}

// The platform reports which CPU architectures the resolved image runs on, and the CLI stamps them
// beside the digest. A reported value replaces what the file wrote. When the platform reports none,
// the file's value is kept and a progress line says so.
func TestServicePublishStampsArchs(t *testing.T) {
	cases := []struct {
		name      string
		fileArchs string
		resolved  string
		wantBody  string
		wantLine  string
	}{
		{"reported wins", `,"archs":["arm64"]`, `{"digest":"sha256:aa","archs":["amd64","arm64"]}`,
			`"archs":["amd64","arm64"]`, ""},
		{"file kept", `,"archs":["arm64"]`, `{"digest":"sha256:aa","archs":null}`,
			`"archs":["arm64"]`, "api: the platform reported no archs; keeping the file's value"},
		{"none", "", `{"digest":"sha256:aa","archs":null}`,
			"", "api: the platform reported no archs; publish needs archs"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var publishBody string
			d, _ := apiDeps(t, func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				if strings.HasSuffix(r.URL.Path, "/versions") {
					publishBody = string(b)
					io.WriteString(w, `{"id":"ver-1","track":"v1","versionNumber":1}`)
					return
				}
				io.WriteString(w, tc.resolved)
			})
			file := writeFixture(t, "app.json", `{"name":"app","definition":{"components":[
				{"id":"api","variants":[{"type":"container","image":"repo:tag"`+tc.fileArchs+`}]}
			]}}`)
			out, err := run1(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1")
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantBody == "" && strings.Contains(publishBody, `"archs"`) {
				t.Errorf("declaration %q, want no archs", publishBody)
			}
			if tc.wantBody != "" && (!strings.Contains(publishBody, tc.wantBody) ||
				strings.Count(publishBody, `"archs"`) != 1) {
				t.Errorf("declaration %q, want exactly %s", publishBody, tc.wantBody)
			}
			if tc.wantLine == "" && strings.Contains(out, "reported no archs") {
				t.Errorf("output %q, want no line about missing archs", out)
			}
			if tc.wantLine != "" && !strings.Contains(out, tc.wantLine+"\n") {
				t.Errorf("output %q, want line %q", out, tc.wantLine)
			}
		})
	}
}
