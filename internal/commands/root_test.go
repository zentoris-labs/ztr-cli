package commands

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// runRootSplit runs a fresh command tree with args and returns stdout and stderr apart.
func runRootSplit(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	root := NewRootCmd()
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(args)
	err = root.Execute()
	return out.String(), errOut.String(), err
}

// TestHelpNeverPrintsEnvValues: no flag default comes from the environment, so no help
// form shows the value of ZENTORIS_TOKEN, ZENTORIS_DOMAIN or ZENTORIS_PROFILE.
func TestHelpNeverPrintsEnvValues(t *testing.T) {
	for _, tt := range []struct{ env, value, flag string }{
		{"ZENTORIS_TOKEN", "envtok-probe-not-real-7d1e", "--token"},
		{"ZENTORIS_DOMAIN", "https://app:pw-probe-not-real-81f0@h.example.test", "--domain"},
		{"ZENTORIS_PROFILE", "profile-probe-not-real-2c5d", "--profile"},
	} {
		t.Run(tt.env, func(t *testing.T) {
			isolate(t)
			t.Setenv(tt.env, tt.value)
			for _, args := range [][]string{
				{"--help"}, {"-h"}, {"help"}, {}, {"service", "--help"}, {"service", "-h"},
				{"auth", "print-access-token", "--help"}, {"schema", "apply", "--help"},
				{"help", "auth"}, {"help", "schema", "apply"}, {"auth"},
			} {
				stdout, stderr, _ := runRootSplit(t, args...)
				if strings.Contains(stdout+stderr, tt.value) {
					t.Errorf("zentoris %v prints %s:\n%s%s", args, tt.env, stdout, stderr)
				}
				if !strings.Contains(stdout+stderr, tt.flag) {
					t.Errorf("zentoris %v: help does not list %s:\n%s%s", args, tt.flag, stdout, stderr)
				}
			}
		})
	}
}

// TestDomainAndProfilePrecedence: the flag beats the environment, which beats the
// default, for --domain and --profile as for --token.
func TestDomainAndProfilePrecedence(t *testing.T) {
	isolate(t)
	t.Setenv("ZENTORIS_PROFILE", "from-env")
	out, err := runRoot(t, "auth", "status")
	if err != nil || !strings.Contains(out, "Active profile: from-env") {
		t.Fatalf("env profile: %v\n%s", err, out)
	}
	out, err = runRoot(t, "--profile", "from-flag", "auth", "status")
	if err != nil || !strings.Contains(out, "from-flag") || strings.Contains(out, "from-env") {
		t.Fatalf("flag profile: %v\n%s", err, out)
	}

	t.Setenv("ZENTORIS_DOMAIN", "a:b") // invalid: only the flag can rescue it
	if _, err := runRoot(t, "version"); err == nil || !strings.Contains(err.Error(), "invalid domain") {
		t.Fatalf("env domain: err = %v, want it applied (and refused)", err)
	}
	if _, err := runRoot(t, "--domain", "example.test", "version"); err != nil {
		t.Fatalf("flag domain: err = %v, want the flag to beat the environment", err)
	}
}

// TestTokenPrecedence: --token beats ZENTORIS_TOKEN, also when given empty, and the
// environment value applies without the flag.
func TestTokenPrecedence(t *testing.T) {
	tests := []struct {
		name string
		env  string
		args []string
		want string // "" for no token
	}{
		{"env only", "fake-env-token", nil, "fake-env-token"},
		{"flag beats env", "fake-env-token", []string{"--token", "fake-flag-token"}, "fake-flag-token"},
		{"flag without env", "", []string{"--token", "fake-flag-token"}, "fake-flag-token"},
		{"empty flag beats env", "fake-env-token", []string{"--token", ""}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolate(t)
			t.Setenv("ZENTORIS_TOKEN", tt.env)
			stdout, _, err := runRootSplit(t, append(tt.args, "auth", "print-access-token")...)
			if tt.want == "" {
				if err == nil {
					t.Fatalf("printed %q, want no credential", stdout)
				}
				return
			}
			if err != nil || strings.TrimSpace(stdout) != tt.want {
				t.Fatalf("printed %q, err %v; want %q", stdout, err, tt.want)
			}
		})
	}
}

// TestStrayArgumentsAndBadFlagsAreNeverEchoed: a secret typed in the wrong place - as a
// command, as a stray argument, as a bad flag or flag value - is never printed back, by
// any command of the tree, cobra's help and completion commands included.
func TestStrayArgumentsAndBadFlagsAreNeverEchoed(t *testing.T) {
	isolate(t)
	const secret = "pw-probe-not-real-3b9c"
	url := "postgres://app:" + secret + "@db.example.test:5432/app"

	// Every command path, from the tree itself, with cobra's help and completion commands
	// added as running the tree adds them. A command that takes one operand (auth switch
	// <profile>, service get <name>) gets one, so what follows it is stray; the operand
	// itself is the command's to report.
	var paths [][]string
	var walk func(c *cobra.Command, path []string)
	walk = func(c *cobra.Command, path []string) {
		run := path
		if c.Args != nil && c.Args(c, nil) != nil && c.Args(c, []string{"operand"}) == nil {
			run = append(append([]string{}, path...), "operand")
		}
		paths = append(paths, run)
		for _, sub := range c.Commands() {
			if sub.Name() == cobra.ShellCompRequestCmd || sub.Name() == cobra.ShellCompNoDescRequestCmd {
				// The shell's completion protocol. Its debug lines on stderr can repeat a bad
				// flag token; the completion scripts discard that stream.
				continue
			}
			walk(sub, append(append([]string{}, path...), sub.Name()))
		}
	}
	tree := NewRootCmd()
	tree.SetOut(io.Discard)
	tree.SetErr(io.Discard)
	tree.InitDefaultHelpCmd()
	tree.InitDefaultCompletionCmd()
	walk(tree, nil)
	if len(paths) < 15 {
		t.Fatalf("walked %d commands, want the whole tree (help and completion included)", len(paths))
	}

	for _, path := range paths {
		for _, bad := range [][]string{
			{url},
			{"--nope=" + url},
			{"-x" + url},
			{"--insecure=" + url},
			{"--var=" + url},
			{"--var", url},
			{"--domain=" + url},
			{"--", url},
		} {
			args := append(append([]string{}, path...), bad...)
			stdout, stderr, _ := runRootSplit(t, args...)
			if strings.Contains(stdout+stderr, secret) {
				t.Errorf("zentoris %v echoes the secret:\n%s%s", args, stdout, stderr)
			}
		}
	}
}

// TestDomainIsNeverEchoed: a URL swapped into --domain or ZENTORIS_DOMAIN is refused
// without printing it.
func TestDomainIsNeverEchoed(t *testing.T) {
	isolate(t)
	const secret = "pw-probe-not-real-c40e"
	url := "https://app:" + secret + "@example.test"
	_, stderr, err := runRootSplit(t, "--domain", url, "version")
	if err == nil || strings.Contains(err.Error()+stderr, secret) || !strings.Contains(err.Error(), "invalid domain") {
		t.Fatalf("flag: err = %v, stderr %q; want an invalid domain without the value", err, stderr)
	}
	t.Setenv("ZENTORIS_DOMAIN", url)
	_, stderr, err = runRootSplit(t, "version")
	if err == nil || strings.Contains(err.Error()+stderr, secret) || !strings.Contains(err.Error(), "invalid domain") {
		t.Fatalf("env: err = %v, stderr %q; want an invalid domain without the value", err, stderr)
	}
}

func TestUnknownCommandFailsWithoutQuoting(t *testing.T) {
	isolate(t)
	_, stderr, err := runRootSplit(t, "postgres://app:pw-probe-not-real@h/db")
	if err == nil {
		t.Fatal("an unknown command succeeded, want an error")
	}
	if want := "unknown command for zentoris; see zentoris --help"; err.Error() != want {
		t.Fatalf("err = %q, want %q", err, want)
	}
	if strings.Contains(stderr, "pw-probe") {
		t.Fatalf("stderr echoes the argument: %s", stderr)
	}
	if _, _, err := runRootSplit(t, "servce"); err == nil || !strings.Contains(err.Error(), "Did you mean this?\n\tservice") {
		t.Fatalf("err = %v, want a suggestion of the service command", err)
	}
	if _, _, err := runRootSplit(t); err != nil {
		t.Fatalf("zentoris without arguments: %v, want help and no error", err)
	}
}

// TestVarEntryIsNeverEchoed: a malformed --var entry is named by its position only.
func TestVarEntryIsNeverEchoed(t *testing.T) {
	isolate(t)
	const secret = "pw-probe-not-real-a7c2"
	_, stderr, err := runRootSplit(t, "service", "publish", "--file", "service.yaml", "--service-id", "svc_123",
		"--var", "A=1", "--var", "postgres://app:"+secret+"@h.example.test/db")
	if err == nil || err.Error() != "invalid --var (entry 2): expected KEY=VALUE" || strings.Contains(stderr, secret) {
		t.Fatalf("err = %v, stderr %q; want the --var entry named by position", err, stderr)
	}
}

func TestParseKVErrorDoesNotQuoteTheEntry(t *testing.T) {
	_, err := parseKV([]string{"A=1", "secret-value-not-real"})
	if err == nil || strings.Contains(err.Error(), "secret-value") || !strings.Contains(err.Error(), "entry 2") {
		t.Fatalf("err = %v, want one naming entry 2 without its text", err)
	}
}

// TestFlagErrorNamesDefinedFlagsOnly: a flag the command defines is named (a missing or
// bad value), never its value; an unknown long flag is named only when its name has the
// shape of a flag name, and never with its value; an unknown shorthand is not named,
// since its group may be the leaked text.
func TestFlagErrorNamesDefinedFlagsOnly(t *testing.T) {
	isolate(t)
	const secret = "Pw.probe/not_real+90bd"
	tests := []struct {
		args []string
		want string
	}{
		{[]string{"service", "list", "--org"}, "zentoris service list: flag --org needs a value; see --help"},
		{[]string{"--insecure=" + secret, "version"}, "zentoris version: invalid value for flag --insecure; see --help"},
		{[]string{"service", "list", "--ogr", secret}, "zentoris service list: unknown flag --ogr; see --help"},
		{[]string{"service", "list", "--ogr=" + secret}, "zentoris service list: unknown flag --ogr; see --help"},
		{[]string{"service", "list", "--" + secret}, "zentoris service list: invalid flag; see --help"},
		{[]string{"service", "list", "--" + strings.Repeat("a", 41)}, "zentoris service list: invalid flag; see --help"},
		{[]string{"version", "-x" + secret}, "zentoris version: invalid flag; see --help"},
	}
	for _, tt := range tests {
		_, stderr, err := runRootSplit(t, tt.args...)
		if err == nil || err.Error() != tt.want {
			t.Errorf("%v: err = %v, want %q", tt.args, err, tt.want)
		}
		if strings.Contains(stderr, secret) {
			t.Errorf("%v: stderr echoes the value: %s", tt.args, stderr)
		}
	}
}

// TestBareRootShowsHelpOnly: bare zentoris and a bare command group show help and exit
// 0 without resolving the domain or the profile, so neither a bad ZENTORIS_DOMAIN nor
// an unreadable state file gets in the way or adds a warning.
func TestBareRootShowsHelpOnly(t *testing.T) {
	isolate(t)
	t.Setenv("ZENTORIS_DOMAIN", "https://not-a-domain.example.test")
	dir := filepath.Join(os.Getenv("HOME"), ".zentoris")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte("{ not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{}, {"auth"}, {"service"}, {"schema"}} {
		stdout, stderr, err := runRootSplit(t, args...)
		if err != nil || stderr != "" || !strings.Contains(stdout, "Usage:") {
			t.Errorf("zentoris %v: err %v, stderr %q, stdout %q; want help, exit 0, nothing on stderr", args, err, stderr, stdout)
		}
	}
}

// TestUnknownSubcommandFails: a mistyped subcommand under a group fails like an unknown
// command at the root, without quoting it.
func TestUnknownSubcommandFails(t *testing.T) {
	isolate(t)
	tests := []struct {
		args []string
		want string
	}{
		{[]string{"service", "pubish"}, "unknown command for zentoris service; see zentoris service --help\n\nDid you mean this?\n\tpublish"},
		{[]string{"auth", "logot"}, "unknown command for zentoris auth; see zentoris auth --help\n\nDid you mean this?\n\tlogin\n\tlogout"},
		{[]string{"schema", "postgres://app:pw-probe-not-real@h/db"}, "unknown command for zentoris schema; see zentoris schema --help"},
	}
	for _, tt := range tests {
		stdout, stderr, err := runRootSplit(t, tt.args...)
		if err == nil || err.Error() != tt.want {
			t.Errorf("%v: err = %v, want %q", tt.args, err, tt.want)
		}
		if strings.Contains(stdout+stderr, "pw-probe") || strings.Contains(stdout, "Usage:") {
			t.Errorf("%v: stdout %q, stderr %q", tt.args, stdout, stderr)
		}
	}
	stdout, _, err := runRootSplit(t, "help", "service", "pubish")
	if err != nil || !strings.Contains(stdout, "Unknown help topic") || strings.Contains(stdout, "pubish") {
		t.Errorf("help service pubish: err %v, stdout %q", err, stdout)
	}
}

// TestCompletionWritesToTheCommandOutput: the completion script goes to the writer the
// caller set, not to the process's stdout.
func TestCompletionWritesToTheCommandOutput(t *testing.T) {
	isolate(t)
	stdout, _, err := runRootSplit(t, "completion", "bash")
	if err != nil || !strings.Contains(stdout, "bash completion") {
		t.Fatalf("err %v, stdout %.80q; want the bash script", err, stdout)
	}
}
