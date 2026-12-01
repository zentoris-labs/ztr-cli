// Package commands assembles the zentoris cobra command tree.
package commands

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/zentoris-labs/ztr-cli/internal/api"
	"github.com/zentoris-labs/ztr-cli/internal/auth"
	"github.com/zentoris-labs/ztr-cli/internal/config"
)

// deps carries the shared, lazily-read dependencies down to each command.
type deps struct {
	cfg      *config.Config
	resolver *auth.Resolver
	api      *api.Client
}

// NewRootCmd builds the zentoris command tree.
func NewRootCmd() *cobra.Command {
	cfg := config.Load()
	resolver := auth.DefaultChain(cfg)
	d := &deps{cfg: cfg, resolver: resolver, api: api.New(cfg, resolver, version)}

	root := &cobra.Command{
		Use:   "zentoris",
		Short: "Zentoris platform CLI",
		Long: "zentoris drives the Zentoris platform API: publish service definitions and manage auth\n" +
			"from your terminal or CI pipeline.",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: false,
		// Root runs (showing help) only so that a stray argument reaches commandArgs: cobra
		// shows help for a command that cannot run before it validates arguments, and its
		// own check for an unknown command quotes the argument.
		Args: commandArgs,
		RunE: showHelp,
	}
	root.SetFlagErrorFunc(flagError)
	// commandArgs asks for suggestions itself; cobra sets this default only on its own path.
	root.SuggestionsMinimumDistance = 2

	f := root.PersistentFlags()
	// No flag's default is taken from the environment, which --help would print: a URL in
	// ZENTORIS_DOMAIN or a token in ZENTORIS_TOKEN can hold a secret. The environment values
	// are applied after parsing, each unless its flag was given.
	env := *cfg
	// Base domain the service URLs derive from (<svc>.api.<domain>). This is the single endpoint
	// knob: the default reaches the hosted platform; point it at another deployment's base domain.
	f.StringVar(&cfg.Domain, "domain", config.DefaultDomain, "base domain for Zentoris service URLs (env ZENTORIS_DOMAIN)")
	f.StringVar(&cfg.Token, "token", "", "explicit bearer token or PAT (env ZENTORIS_TOKEN)")
	f.StringVar(&cfg.Profile, "profile", "", "named profile / login to act as (env ZENTORIS_PROFILE)")
	f.BoolVar(&cfg.Insecure, "insecure", cfg.Insecure, "skip TLS verification for self-signed local dev")

	// After flags parse, re-derive the base URLs from --domain; an explicit --insecure still wins
	// over the derived TLS default. This runs in OnInitialize, which cobra invokes for the executed
	// command regardless of any subcommand's own PersistentPreRunE, so domain resolution can never
	// be silently shadowed; the root hook surfaces its error.
	var resolveErr error
	cobra.OnInitialize(func() {
		quietBuiltins(root)
		if !f.Changed("domain") {
			cfg.Domain = env.Domain
		}
		if !f.Changed("token") {
			cfg.Token = env.Token
		}
		if !f.Changed("profile") {
			cfg.Profile = env.Profile
		}
		if helpOnly(root) {
			// The command runs only to show help or a completion script, or to refuse a
			// stray argument; a bad setting or state file must not get in the way.
			return
		}
		resolveErr = cfg.ApplyDomain(f.Changed("insecure"))
		cfg.ProfileFromFlag = f.Changed("profile")
		// One resolution rule for every command (login included): --profile > ZENTORIS_PROFILE >
		// active profile. The active profile is always concrete ("default" until `auth switch`), so
		// there is no separate fallback here.
		if resolveErr == nil && !cfg.ProfileFromFlag && os.Getenv("ZENTORIS_PROFILE") == "" {
			active, err := auth.ActiveProfile()
			if err != nil {
				// A corrupt/unreadable state file must not silently make every command run as the
				// default profile - warn, then proceed on "default" so `auth login`/`auth switch`
				// can still rewrite the state and recover.
				fmt.Fprintf(root.ErrOrStderr(), "warning: could not read the active profile (%v); using \"default\".\n", err)
				active = "default"
			}
			cfg.Profile = active
		}
	})
	root.PersistentPreRunE = func(_ *cobra.Command, _ []string) error {
		return resolveErr
	}

	root.AddCommand(
		newAuthCmd(d),
		newServiceCmd(d),
		newSchemaCmd(),
		newVersionCmd(),
	)
	for _, c := range root.Commands() {
		if c.HasSubCommands() {
			asGroup(c)
		}
	}
	return root
}

// asGroup makes a command group refuse an unknown subcommand the way the root does, with
// a non-zero exit, instead of showing its help and exiting 0.
func asGroup(c *cobra.Command) {
	c.Args, c.RunE = commandArgs, showHelp
	c.SuggestionsMinimumDistance = 2
}

func showHelp(c *cobra.Command, _ []string) error { return c.Help() }

// helpOnly reports whether the command being run only shows help, a completion script or
// refuses a stray argument: the root, a command group, or cobra's help or completion
// commands. cobra parses the flags of the command it runs only.
func helpOnly(root *cobra.Command) bool {
	if root.Flags().Parsed() {
		return true
	}
	for _, c := range root.Commands() {
		if c.Name() == "completion" && c.HasSubCommands() {
			for _, sub := range c.Commands() {
				if sub.Flags().Parsed() {
					return true
				}
			}
		}
		if (c.HasSubCommands() || c.Name() == "help") && c.Flags().Parsed() {
			return true
		}
	}
	return false
}

// commandArgs refuses an unknown command without quoting it: a secret typed in the wrong
// place would otherwise be printed back. Suggestions name only commands.
func commandArgs(c *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	msg := fmt.Sprintf("unknown command for %s; see %s --help", c.CommandPath(), c.CommandPath())
	if s := c.SuggestionsFor(args[0]); len(s) > 0 {
		msg += "\n\nDid you mean this?\n\t" + strings.Join(s, "\n\t")
	}
	return errors.New(msg)
}

// quietBuiltins keeps cobra's help and completion commands from quoting a stray argument:
// the help command's unknown topic and the completion commands' unknown command would
// print it back. It runs once cobra has added them as the tree runs - adding them earlier
// would fix the completion commands' output to the writer set at that time.
// quietAnnotation marks a help command quietBuiltins has already wrapped.
const quietAnnotation = "zentoris-quiet"

func quietBuiltins(root *cobra.Command) {
	for _, c := range root.Commands() {
		switch {
		case c.Name() == "help" && c.Annotations[quietAnnotation] == "":
			c.Annotations = map[string]string{quietAnnotation: "y"}
			show := c.Run
			c.Run = func(c *cobra.Command, args []string) {
				found, rest, err := c.Root().Find(args)
				if found == nil || err != nil || (found.HasSubCommands() && len(rest) > 0) {
					c.Printf("Unknown help topic; see %s --help\n", c.Root().CommandPath())
					cobra.CheckErr(c.Root().Usage())
					return
				}
				show(c, args)
			}
		case c.Name() == "completion":
			c.Args = noArgs
			for _, sub := range c.Commands() {
				sub.Args = noArgs
			}
		}
	}
}
