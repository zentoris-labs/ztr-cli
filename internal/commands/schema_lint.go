package commands

import (
	"errors"

	"github.com/spf13/cobra"

	"github.com/zentoris-labs/ztr-cli/schema"
)

// errLintRefused is the error of a lint whose report refuses the file set; the report
// itself, already printed, says why.
var errLintRefused = errors.New("the migration files were refused; see the report")

func newSchemaLintCmd() *cobra.Command {
	var dir string
	cmd := &cobra.Command{
		Use:   "lint --dir <migrations-dir>",
		Short: "Check migration files and print the compile report",
		Long: "lint runs every check the schema package applies to a versioned migration set - statement\n" +
			"splitting, the transaction-mode directive, refusals, destructive changes, lock hazards and\n" +
			"other warnings - and prints the report as JSON. It exits non-zero when the set is refused.\n" +
			"It reads only the directory: no database and no network.",
		Args: schemaNoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			files, err := readMigrationDir(dir)
			if err != nil {
				return err
			}
			in := schema.VersionedInput{Files: make(map[string]string, len(files))}
			for name, content := range files {
				in.Files[name] = string(content)
			}
			report := schema.CompileVersioned(in)
			if err := renderSchema(c, report); err != nil {
				return err
			}
			if !report.Accepted {
				return errLintRefused
			}
			return nil
		},
	}
	cmd.SetFlagErrorFunc(schemaFlagError)
	cmd.Flags().StringVar(&dir, "dir", "", "directory holding the *.sql migration files (required)")
	return cmd
}
