package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// noArgs refuses positional arguments without quoting them: a secret (a database URL, a
// token) typed without its flag would otherwise be printed back.
func noArgs(c *cobra.Command, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("%s takes no arguments, only flags; see --help", c.CommandPath())
	}
	return nil
}

// flagError replaces a flag parse error, which quotes the offending token or value (a
// mistyped --database-url=<url> included), with one that quotes no value. A flag the
// command defines is named. An unknown long flag is named - its name only, never a
// "=value", which pflag does not keep - when the name has the shape of a flag name
// (flagNamePattern): anything else may be leaked text. An unknown shorthand is never
// named, since pflag reports its whole group, which may be text.
func flagError(c *cobra.Command, err error) error {
	var required *pflag.ValueRequiredError
	var invalid *pflag.InvalidValueError
	var unknown *pflag.NotExistError
	switch {
	case errors.As(err, &required):
		return fmt.Errorf("%s: flag --%s needs a value; see --help", c.CommandPath(), required.GetFlag().Name)
	case errors.As(err, &invalid):
		return fmt.Errorf("%s: invalid value for flag --%s; see --help", c.CommandPath(), invalid.GetFlag().Name)
	case errors.As(err, &unknown) && unknown.GetSpecifiedShortnames() == "" && len(unknown.GetSpecifiedName()) <= 40 && flagNamePattern.MatchString(unknown.GetSpecifiedName()):
		return fmt.Errorf("%s: unknown flag --%s; see --help", c.CommandPath(), unknown.GetSpecifiedName())
	}
	return fmt.Errorf("%s: invalid flag; see --help", c.CommandPath())
}

// flagNamePattern is the shape of a flag name an error may repeat: lower-case words of
// letters and digits joined by single dashes, at most 40 characters.
var flagNamePattern = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

// pathError reports a failure to read the path given in flag (for example "--file")
// without quoting the path: a value meant for another flag, a database URL say, may have
// been swapped in. It names the flag and the kind of failure; a file found inside a
// directory given in flag is named by its base name only. Errors that are not about a
// path pass unchanged.
func pathError(flag, value string, err error) error {
	var pe *fs.PathError
	if !errors.As(err, &pe) {
		return err
	}
	kind := "cannot be read"
	switch {
	case errors.Is(err, fs.ErrNotExist):
		kind = "not found"
	case errors.Is(err, fs.ErrPermission):
		kind = "permission denied"
	case errors.Is(err, syscall.ENOTDIR):
		kind = "not a directory"
	case errors.Is(err, syscall.EISDIR):
		kind = "is a directory"
	}
	if pe.Path != value && filepath.Dir(pe.Path) == filepath.Clean(value) {
		return fmt.Errorf("%s: %s: %s", flag, filepath.Base(pe.Path), kind)
	}
	return fmt.Errorf("%s: %s", flag, kind)
}

// parseKV turns the --var entries, []{"KEY=VALUE"}, into a map, erroring on malformed
// entries. An error names the entry by position, not by its text, which may be a secret
// value.
func parseKV(pairs []string) (map[string]string, error) {
	out := make(map[string]string, len(pairs))
	for i, p := range pairs {
		k, v, ok := strings.Cut(p, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("invalid --var (entry %d): expected KEY=VALUE", i+1)
		}
		out[k] = v
	}
	return out, nil
}

// render prints v as indented JSON.
func render(cmd *cobra.Command, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	fmt.Fprintln(cmd.OutOrStdout(), string(b))
	return nil
}

// safePrefix returns a short, non-secret prefix of a token for status output.
func safePrefix(tok string) string {
	if len(tok) <= 8 {
		return "****"
	}
	return tok[:8]
}
