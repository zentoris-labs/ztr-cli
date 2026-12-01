package commands

import (
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/zentoris-labs/ztr-cli/schema"
)

func newSchemaCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "schema",
		Short: "Check and apply versioned SQL migration files",
		Long: "schema works on a directory of versioned SQL migration files: the *.sql files directly\n" +
			"inside it, applied in file-name order. It needs no Zentoris login and makes no API call.",
	}
	cmd.SetFlagErrorFunc(schemaFlagError)
	cmd.AddCommand(newSchemaLintCmd(), newSchemaApplyCmd())
	return cmd
}

// schemaNoArgs refuses positional arguments without quoting them: a database URL typed
// without its flag would otherwise be printed, password included.
func schemaNoArgs(c *cobra.Command, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("%s takes no arguments, only flags; see --help", c.CommandPath())
	}
	return nil
}

// schemaFlagError replaces a flag parse error, which quotes the offending token (a
// mistyped --database-url=<url> included), with one that quotes nothing.
func schemaFlagError(c *cobra.Command, _ error) error {
	return fmt.Errorf("%s: invalid flag; see --help", c.CommandPath())
}

// readMigrationDir reads the migration files of --dir the way the schema package does.
// A directory without any *.sql file is an error here, so a mistyped --dir cannot pass
// as an empty, accepted set.
func readMigrationDir(dir string) (map[string][]byte, error) {
	if dir == "" {
		return nil, fmt.Errorf("--dir is required")
	}
	files, err := schema.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("--dir %s holds no *.sql migration files", dir)
	}
	return files, nil
}

// renderSchema prints v as indented JSON without HTML escaping, so a '<' or '&' in a
// message reads as written.
func renderSchema(c *cobra.Command, v any) error {
	enc := json.NewEncoder(c.OutOrStdout())
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
