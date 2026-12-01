package commands

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/zentoris-labs/ztr-cli/internal/catalog"
)

// publishedVersion is the command's JSON result: what was published, and where.
type publishedVersion struct {
	Service       string `json:"service"`
	ServiceID     string `json:"serviceId"`
	Track         string `json:"track"`
	VersionID     string `json:"versionId"`
	VersionNumber int    `json:"versionNumber"`
	// Schema is where the version's schema compile ended, with its report; absent when the
	// version declares no schema.
	Schema *publishedSchema `json:"schema,omitempty"`
}

// publishedSchema is the compile outcome in the JSON result. The steps' SQL is left out: it is
// the published files again.
type publishedSchema struct {
	Status string          `json:"status"`
	Type   string          `json:"type,omitempty"`
	Hash   string          `json:"hash,omitempty"`
	Report json.RawMessage `json:"report,omitempty"`
}

func newServicePublishCmd(d *deps) *cobra.Command {
	var (
		file      string
		serviceID string
		track     string
		sets      []string
		dryRun    bool
	)
	cmd := &cobra.Command{
		Use:   "publish",
		Short: "Publish a new immutable version of one service",
		Long: "Publish the definition committed in a file as a new immutable version of one service.\n" +
			"Built for CI, e.g.:\n\n" +
			"  zentoris service publish -f infra/my-api.json --service-id $SERVICE_ID --var commit=$GITHUB_SHA\n\n" +
			"The service must already exist (this command never creates one) and is named by id, so\n" +
			"the same committed file publishes to any deployment - what differs between deployments is\n" +
			"the id, which belongs in the pipeline's configuration rather than in the repository.\n\n" +
			"An infrastructure component may keep its OpenTofu code as real files: give its inline source\n" +
			"a `dir` relative to this file instead of a `files` map, and the infrastructure code in that\n" +
			"directory (.tf, .tfvars, .tf.json, .tfvars.json) is read and published as its contents.\n" +
			"Nothing on disk is published that the directory does not hold - no subdirectory is descended\n" +
			"into and no symlink followed.\n\n" +
			"A component's `schema` may likewise give a `dir` instead of `files`: the .sql files in that\n" +
			"directory are read and published as `files`. That directory may sit above this file, but\n" +
			"only inside the git work tree holding it (with symlinks resolved); outside a work tree it\n" +
			"must sit beneath this file. An entry that looks like a migration but cannot be one - a name\n" +
			"ending in .SQL, a dot-name, a symlink or directory named *.sql, a NUL byte - is refused.\n\n" +
			"Container images are resolved to digests first, because publish itself is network-free and\n" +
			"only validates that every image is pinned. The ${...} form stays in the image reference and\n" +
			"the digest is stamped beside it, so both what was written and what it locked to are kept.\n" +
			"The platform also reports the image's CPU archs, stamped as `archs`; publish is rejected\n" +
			"without them. An `archs` set by hand on an unpinned variant is kept when the platform\n" +
			"reports none.\n\n" +
			"Publish one service per call. Several services are several calls, independent of each\n" +
			"other, so one failing leaves the rest untouched.\n\n" +
			"A version with a managed schema is compiled by the platform after it is published. publish\n" +
			"waits for that compile (at most 10 minutes), prints its report on stderr - refusals, files\n" +
			"flagged as destructive, lock hazards and warnings, each with the fix the platform suggests -\n" +
			"and adds the outcome to its JSON result. It exits non-zero when the schema was rejected,\n" +
			"when the wait ran out, and when the result could not be read; in each case the version is\n" +
			"already published, so publishing again adds another version rather than retrying this one.\n" +
			"The JSON result is printed on failure too, so the version id is never lost: a pipeline must\n" +
			"check the exit status (set -o pipefail when piping it) or that .schema.status is \"ready\".\n" +
			"A version published as ready whose report cannot be read exits 0 with a warning. Reading\n" +
			"the compile result needs the main:services:read scope.\n\n" +
			"Authenticates with any configured credential source (see `zentoris auth status`).",
		Args: noArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if file == "" {
				return fmt.Errorf("--file is required")
			}
			if serviceID == "" {
				return fmt.Errorf("--service-id is required")
			}
			vars, err := parseKV(sets)
			if err != nil {
				return err
			}
			raw, err := os.ReadFile(file)
			if err != nil {
				return pathError("--file", file, err)
			}
			svc, err := catalog.Parse(raw)
			if err != nil {
				return err
			}

			definition, err := catalog.Decode(svc.Definition)
			if err != nil {
				return fmt.Errorf("service %q: %w", svc.Name, err)
			}
			inlined, err := inlineSources(definition, filepath.Dir(file))
			if err != nil {
				return fmt.Errorf("service %q: %w", svc.Name, err)
			}

			if dryRun {
				out := c.OutOrStdout()
				fmt.Fprintln(out, "DRY RUN")
				fmt.Fprintf(out, "  publish %s -> POST /services/%s/versions (track %s)\n",
					svc.Name, serviceID, track)
				for _, source := range inlined {
					fmt.Fprintf(out, "  inlined %s from %s\n", source.label(), source.Dir)
					for _, f := range source.Files {
						fmt.Fprintf(out, "    %s (%d bytes)\n", f.Name, f.Bytes)
					}
				}
				fmt.Fprintln(out,
					"  the service is not read and no image is resolved, so this proves the file, not the target")
				return nil
			}

			// A signal while publish waits for the schema compile still prints the published
			// version; once the first one has landed the handler is dropped, so a second one
			// kills the process.
			ctx, stop := signal.NotifyContext(c.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			go func() { <-ctx.Done(); stop() }()
			progress := c.ErrOrStderr()

			for _, source := range inlined {
				fmt.Fprintf(progress, "inlined %s from %s (%d files, %d bytes)\n",
					source.label(), source.Dir, len(source.Files), source.bytes())
			}
			for _, image := range definition.UnpinnedImages() {
				resolved, err := resolveImage(ctx, d, serviceID, image.Image, vars)
				if err != nil {
					return fmt.Errorf("service %q component %q: %w", svc.Name, image.Component, err)
				}
				image.SetDigest(resolved.Digest)
				// No archs reported (older platform, or the registry did not say): keep the file's value.
				switch {
				case len(resolved.Archs) > 0:
					image.SetArchs(resolved.Archs)
				case image.HasArchs():
					fmt.Fprintf(progress, "%s: the platform reported no archs; keeping the file's value\n", image.Component)
				default:
					fmt.Fprintf(progress, "%s: the platform reported no archs; publish needs archs\n", image.Component)
				}
				fmt.Fprintf(progress, "pinned %s -> %s\n", image.Image, resolved.Digest)
			}

			body := map[string]any{"track": track, "declaration": definition.Body()}
			if len(vars) > 0 {
				body["variables"] = vars
			}
			var out struct {
				ID            string `json:"id"`
				Track         string `json:"track"`
				VersionNumber int    `json:"versionNumber"`
				SchemaStatus  string `json:"schemaStatus"`
			}
			path := "/services/" + url.PathEscape(serviceID) + "/versions"
			if err := d.api.Do(ctx, http.MethodPost, path, body, "", &out); err != nil {
				return fmt.Errorf("publish %q: %w", svc.Name, err)
			}
			fmt.Fprintf(progress, "published %s %s-%d (version %s)\n", svc.Name, out.Track, out.VersionNumber, out.ID)

			result := publishedVersion{
				Service:       svc.Name,
				ServiceID:     serviceID,
				Track:         out.Track,
				VersionID:     out.ID,
				VersionNumber: out.VersionNumber,
			}
			// No schema status: the version declares no schema (or the platform predates schemas),
			// and there is nothing to wait for.
			if out.SchemaStatus == "" {
				return renderSchema(c, result)
			}
			wait := schemaWait{d: d, progress: progress, serviceID: serviceID, versionID: out.ID, postStatus: out.SchemaStatus}
			compiled, err := wait.wait(ctx)
			switch {
			case err != nil && ctx.Err() == nil && out.SchemaStatus == schemaReady:
				// The publish already said ready; only the report is missing.
				fmt.Fprintf(progress, "warning: the schema is ready, but its compile report could not be read: %v\n", err)
				result.Schema = &publishedSchema{Status: schemaReady}
				return renderSchema(c, result)
			case err != nil && ctx.Err() == nil && out.SchemaStatus == schemaRejected:
				result.Schema = &publishedSchema{Status: schemaRejected}
				if rerr := renderSchema(c, result); rerr != nil {
					return rerr
				}
				return fmt.Errorf("%w; its compile report could not be read: %w", errSchemaRejected, err)
			case err != nil:
				// The version exists either way: print its id for the pipeline before failing.
				result.Schema = &publishedSchema{Status: out.SchemaStatus}
				if rerr := renderSchema(c, result); rerr != nil {
					return rerr
				}
				return err
			}
			printCompileReport(progress, compiled)
			result.Schema = &publishedSchema{
				Status: compiled.Status,
				Type:   compiled.Type,
				Hash:   compiled.Hash,
			}
			if string(compiled.Report) != "null" {
				result.Schema.Report = compiled.Report
			}
			if err := renderSchema(c, result); err != nil {
				return err
			}
			if compiled.Status == schemaRejected {
				if result.Schema.Report == nil {
					return fmt.Errorf("%w; the platform gave no compile report", errSchemaRejected)
				}
				return fmt.Errorf("%w; see the report above", errSchemaRejected)
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&file, "file", "f", "", "definition file to publish (required)")
	cmd.Flags().StringVar(&serviceID, "service-id", "", "id of the service to publish onto (required)")
	cmd.Flags().StringVar(&track, "track", "v1", "track to publish onto")
	cmd.Flags().StringArrayVar(&sets, "var", nil, "value for a definition ${name} placeholder, KEY=VALUE (repeatable)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "read and check the file, then print what would be published")
	return cmd
}

// inlinedSource records one expanded inline tool source, for the progress line that tells the
// operator which local files became part of the published version.
type inlinedSource struct {
	Component string
	Dir       string
	Files     []catalog.InlinedFile
	Schema    bool // a component's schema files, rather than its OpenTofu source
}

// label names what was inlined: an OpenTofu source by its component, a schema as that component's.
func (s inlinedSource) label() string {
	if s.Schema {
		return "schema of " + s.Component
	}
	return s.Component
}

func (s inlinedSource) bytes() int {
	n := 0
	for _, f := range s.Files {
		n += f.Bytes
	}
	return n
}

// inlineSources reads every inline tool source and component schema that names a directory and
// replaces it with the file contents the platform stores. It runs before the image pass and before the dry-run report, because
// it needs no network and a definition that cannot be assembled locally is not worth resolving
// images for.
func inlineSources(definition *catalog.Definition, baseDir string) ([]inlinedSource, error) {
	dirs, err := definition.InlineDirs()
	if err != nil {
		return nil, err
	}
	out := make([]inlinedSource, 0, len(dirs))
	for _, dir := range dirs {
		files, err := dir.Expand(baseDir)
		if err != nil {
			return nil, fmt.Errorf("component %q: %w", dir.Component, err)
		}
		out = append(out, inlinedSource{Component: dir.Component, Dir: dir.Dir, Files: files})
	}
	schemas, err := definition.SchemaDirs()
	if err != nil {
		return nil, err
	}
	for _, dir := range schemas {
		files, err := dir.Expand(baseDir)
		if err != nil {
			return nil, fmt.Errorf("component %q schema: %w", dir.Component, err)
		}
		out = append(out, inlinedSource{Component: dir.Component, Dir: dir.Dir, Files: files, Schema: true})
	}
	return out, nil
}
