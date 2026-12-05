package commands

import (
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/zentoris-labs/ztr-cli/schema"
)

// databaseURLEnv names the environment variable that supplies --database-url.
const databaseURLEnv = "ZENTORIS_DATABASE_URL"

func newSchemaApplyCmd() *cobra.Command {
	var dir, databaseURL, adoptDbUpTable, baseline string
	var allowDestructive bool
	cmd := &cobra.Command{
		Use:   "apply --dir <migrations-dir> --database-url <postgres-url>",
		Short: "Apply pending migration files to a PostgreSQL database",
		Long: "apply applies the pending *.sql files of --dir to the database, in file-name order, and\n" +
			"records each in the ledger table zentoris.schema_migrations inside that database, so a\n" +
			"second run applies nothing. It is the Apply of the exported schema package. It prints the\n" +
			"run's result as JSON and exits non-zero unless the verdict is \"applied\" or \"up-to-date\".\n" +
			"Progress lines go to stderr.\n\n" +
			"A pending file that deletes or may rewrite data (DROP TABLE, DROP SCHEMA, any DROP ...\n" +
			"CASCADE, TRUNCATE, a DELETE or UPDATE without WHERE, a MERGE that updates or deletes,\n" +
			"a column type change, a DO block, ...) is applied only with --allow-destructive. The\n" +
			"check reads each statement, not the code it calls: CALL, a SELECT of a function, an\n" +
			"UPDATE or DELETE whose WHERE matches every row and a few others are not flagged (see\n" +
			"the schema package's documentation). The run is all or\n" +
			"nothing: when a destructive file is not allowed, no file is applied, not even the\n" +
			"additive files before it. An empty database is the exception: it gets every file,\n" +
			"destructive ones included, without the flag.\n\n" +
			"The database is a postgres:// URL from --database-url or " + databaseURLEnv + "; it is\n" +
			"never printed. Fields the URL leaves out come from the PG* environment variables\n" +
			"(PGUSER, PGPASSWORD, PGDATABASE, ...), as with any libpq client. Without sslmode the URL\n" +
			"means sslmode=prefer: TLS without a certificate check, and a silent fallback to an\n" +
			"unencrypted connection. Use sslmode=verify-full for any database not on this machine;\n" +
			"sslmode=disable suits only a local throwaway database. A database that already\n" +
			"has a schema but no ledger is refused unless --adopt-dbup-table or --baseline says which\n" +
			"files it already holds.",
		Args: noArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			// Resolved here, not as the flag's default, so --help never prints the URL. A blank
			// flag falls back to the environment like an absent one.
			url := databaseURL
			if strings.TrimSpace(url) == "" {
				url = os.Getenv(databaseURLEnv)
			}
			if strings.TrimSpace(url) == "" {
				return fmt.Errorf("--database-url (or %s) is required", databaseURLEnv)
			}
			if strings.ContainsAny(baseline, `/\`) {
				return fmt.Errorf("--baseline takes the name of a file in --dir, not a path")
			}
			files, err := readMigrationDir(dir)
			if err != nil {
				return err
			}
			in := schema.ApplyInput{
				Files:    files,
				Baseline: baseline,
				Approval: schema.ApproveAdditiveOnly,
				Log:      c.ErrOrStderr(),
			}
			if allowDestructive {
				in.Approval = schema.ApproveAll
			}
			if adoptDbUpTable != "" {
				in.Adopt = &schema.Adoption{Tool: schema.AdoptToolDbUp, Table: adoptDbUpTable}
			}

			// The first Ctrl-C cancels the running statement on the server instead of leaving
			// it behind; once it has, the signal handler is dropped, so a second one kills the
			// process.
			ctx, stop := signal.NotifyContext(c.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			go func() { <-ctx.Done(); stop() }()
			db, err := schema.Open(ctx, url)
			if err != nil {
				return err
			}
			defer func() { _ = db.Close() }()

			res, applyErr := schema.Apply(ctx, db, in)
			if err := renderSchema(c, res); err != nil {
				return err
			}
			if applyErr != nil {
				return applyErr
			}
			switch res.Verdict {
			case schema.VerdictApplied, schema.VerdictUpToDate:
				return nil
			case schema.VerdictNeedsApproval:
				var names []string
				for _, p := range res.Pending {
					if p.Destructive && !p.Approved {
						names = append(names, p.Name)
					}
				}
				return fmt.Errorf("nothing was applied: %s deletes or may rewrite data; review it and re-run with --allow-destructive",
					strings.Join(names, ", "))
			default:
				return fmt.Errorf("the run ended %q; see the result", res.Verdict)
			}
		},
	}
	cmd.SetFlagErrorFunc(flagError)
	f := cmd.Flags()
	f.StringVar(&dir, "dir", "", "directory holding the *.sql migration files (required)")
	f.StringVar(&databaseURL, "database-url", "", "postgres:// URL of the target database (env "+databaseURLEnv+")")
	f.BoolVar(&allowDestructive, "allow-destructive", false,
		"also apply pending files that delete or may rewrite data")
	f.StringVar(&adoptDbUpTable, "adopt-dbup-table", "",
		"on an empty ledger, record the files listed in this DbUp journal table (<schema>.<table>) as applied")
	f.StringVar(&baseline, "baseline", "",
		"on an empty ledger, record this file of --dir (a file name, not a path) and every file sorting before it as applied")
	cmd.MarkFlagsMutuallyExclusive("adopt-dbup-table", "baseline")
	return cmd
}
