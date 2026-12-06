package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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

// TestCompletionWritesToTheCommandOutput: the completion script goes to the writer the
// caller set, not to the process's stdout.
func TestCompletionWritesToTheCommandOutput(t *testing.T) {
	isolate(t)
	stdout, _, err := runRootSplit(t, "completion", "bash")
	if err != nil || !strings.Contains(stdout, "bash completion") {
		t.Fatalf("err %v, stdout %.80q; want the bash script", err, stdout)
	}
}
