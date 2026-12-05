package commands

import (
	"encoding/json"
	"errors"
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
	cmd.SetFlagErrorFunc(flagError)
	cmd.AddCommand(newSchemaLintCmd(), newSchemaApplyCmd())
	return cmd
}

// readMigrationDir reads the migration files of --dir the way the schema package does.
// A directory without any *.sql file is an error here, so a mistyped --dir cannot pass
// as an empty, accepted set.
func readMigrationDir(dir string) (map[string][]byte, error) {
	if dir == "" {
		return nil, fmt.Errorf("--dir is required")
	}
	// No error quotes --dir: a value meant for another flag, a database URL with its
	// password say, may have been swapped in.
	files, err := schema.ReadDir(dir)
	if err != nil {
		return nil, pathError("--dir", dir, err)
	}
	if len(files) == 0 {
		return nil, errors.New("--dir holds no *.sql migration files")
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
