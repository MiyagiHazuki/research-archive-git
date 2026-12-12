// Package cli implements the rag user commands. Each invocation owns its
// configuration, command tree and output streams.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"rag.local/client/internal/config"
	"rag.local/client/internal/i18n"
	"rag.local/client/internal/remote"
)

type options struct {
	path, name string
	timeout    string
	languages  []string
	json       bool
}

func (o *options) bind(f *pflag.FlagSet) {
	f.StringVar(&o.path, "config", "", "flag.config")
	f.StringVar(&o.name, "remote", "", "flag.remote")
	f.StringVar(&o.timeout, "timeout", "", "flag.timeout")
	f.StringArrayVar(&o.languages, "language", nil, "flag.language")
	f.BoolVar(&o.json, "json", false, "flag.json")
}

type cli struct {
	options
	out          io.Writer
	lang, accept string
	settings     config.Config
	limit        time.Duration
	helpErr      error
}

func (c *cli) text(key string) string { return i18n.Text(c.lang, key) }

// Run returns the process exit code. No command opens a connection until its
// arguments and the selected origin's credentials have passed validation.
func Run(ctx context.Context, args []string, out, errOut io.Writer) int {
	c := &cli{out: out}
	root := c.commands()
	// An empty invocation must use this caller's arguments, never os.Args.
	root.SetArgs(append([]string{}, args...))
	root.SetOut(out)
	root.SetErr(errOut)
	err := root.ExecuteContext(ctx)
	if err == nil {
		err = c.helpErr
	}
	if err == nil {
		return 0
	}
	if c.lang == "" {
		// Cobra may reject a command before parsing persistent flags. Recover
		// just the presentation options, never a connection or a credential.
		probe := pflag.NewFlagSet("rag", pflag.ContinueOnError)
		probe.SetOutput(io.Discard)
		probe.ParseErrorsAllowlist.UnknownFlags = true
		c.options.bind(probe)
		_ = probe.Parse(args)
		_ = c.prepare(true)
	}
	return c.fail(errOut, err)
}

func (c *cli) prepare(help bool) error {
	cfg, err := config.Load(c.path)
	var ok bool
	c.lang, c.accept, ok = i18n.Select(c.languages, cfg.Language)
	if !ok {
		return errLanguage
	}
	if err != nil && !help {
		return err
	}
	c.settings = cfg
	return nil
}

func (c *cli) commands() *cobra.Command {
	root := c.group("rag", "root")
	root.SilenceErrors, root.SilenceUsage = true, true
	root.CompletionOptions.DisableDefaultCmd = true
	c.options.bind(root.PersistentFlags())
	root.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		if cmd.Flags().Changed("timeout") {
			limit, err := time.ParseDuration(c.timeout)
			if err != nil || limit <= 0 {
				return errTimeout
			}
			c.limit = limit
		}
		return nil
	}
	root.PersistentFlags().BoolP("help", "h", false, "help.short")
	root.SetHelpFunc(func(cmd *cobra.Command, _ []string) { c.helpErr = c.help(cmd) })
	root.SetHelpCommand(&cobra.Command{Use: "help [command]", Short: "help.short", RunE: func(_ *cobra.Command, args []string) error {
		cmd, rest, err := root.Find(args)
		if err != nil || len(rest) != 0 {
			return errArguments
		}
		return c.help(cmd)
	}})
	cfg := c.group("config", "config")
	cfg.AddCommand(c.showConfig(), &cobra.Command{Use: "validate", Short: "config.validate", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := c.open(cmd)
			if err != nil {
				return err
			}
			defer client.Close()
			return c.result(map[string]bool{"valid": true}, c.text("config.valid"))
		},
	})
	root.AddCommand(cfg, c.capabilities(), c.quota(), c.repos(), c.language(), c.skill())
	c.addTransfers(root)
	c.addHistory(root)
	return root
}

func (c *cli) group(use, key string) *cobra.Command {
	return &cobra.Command{Use: use, Short: key, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return c.help(cmd)
	}}
}

func (c *cli) profile(cmd *cobra.Command) (string, config.Remote, error) {
	if cmd.Flags().Changed("config") && c.path == "" || cmd.Flags().Changed("remote") && c.name == "" {
		return "", config.Remote{}, errArguments
	}
	if err := c.prepare(false); err != nil {
		return "", config.Remote{}, err
	}
	return c.settings.Resolve(c.name)
}

// open prepares a transport without dialing. Validation commands can check a
// configuration offline, using exactly the same rules as an online command.
func (c *cli) open(cmd *cobra.Command) (*remote.Client, error) {
	_, server, err := c.profile(cmd)
	if err != nil {
		return nil, err
	}
	token, roots, err := server.Credentials()
	if err != nil {
		return nil, err
	}
	return remote.New(server.URL, token, c.accept, roots)
}

// Start one budget after local settings are loaded. Subrequests, backoff,
// lease renewal and verification polling all inherit its remaining time.
func (c *cli) operationContext(parent context.Context) (context.Context, context.CancelFunc) {
	limit := c.limit
	if limit == 0 {
		limit = c.settings.Timeout
	}
	if limit == 0 {
		limit = remote.DefaultTimeout
	}
	return context.WithTimeout(parent, limit)
}

type action func(context.Context, *remote.Client) error

func (c *cli) request(cmd *cobra.Command, run action) error {
	client, err := c.open(cmd)
	if err != nil {
		return err
	}
	defer client.Close()
	ctx, cancel := c.operationContext(cmd.Context())
	defer cancel()
	return run(ctx, client)
}

func (c *cli) help(cmd *cobra.Command) error {
	if err := c.prepare(true); err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n%s: %s", c.text(cmd.Short), c.text("help.usage"), cmd.CommandPath())
	if _, args, found := strings.Cut(cmd.Use, " "); found {
		fmt.Fprintf(&b, " %s", args)
	}
	if cmd.HasSubCommands() {
		fmt.Fprintf(&b, " <command>\n\n%s:\n", c.text("help.commands"))
		tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
		for _, child := range cmd.Commands() {
			if child.IsAvailableCommand() || child.Name() == "help" {
				fmt.Fprintf(tw, "  %s\t%s\n", child.Name(), c.text(child.Short))
			}
		}
		tw.Flush()
	} else {
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "\n%s:\n", c.text("help.flags"))
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	cmd.InheritedFlags() // merge global flags even for 'rag help repo list'
	cmd.Flags().VisitAll(func(f *pflag.Flag) {
		if f.Hidden {
			return
		}
		name := "--" + f.Name
		if f.Shorthand != "" {
			name = "-" + f.Shorthand + ", " + name
		}
		if f.NoOptDefVal == "" {
			value := map[string]string{"config": "FILE", "remote": "NAME", "timeout": "DURATION", "language": "TAG", "limit": "N", "cursor": "ID", "message": "TEXT"}[f.Name]
			name += " " + value
		}
		fmt.Fprintf(tw, "  %s\t%s\n", name, c.text(f.Usage))
	})
	tw.Flush()
	if _, err := io.WriteString(c.out, b.String()); err != nil {
		return errOutput
	}
	return nil
}

var (
	errArguments = errors.New("invalid_argument")
	errTimeout   = errors.New("invalid_timeout")
	errLanguage  = errors.New("unsupported_language")
	errRepoID    = errors.New("invalid_repository_id")
	errName      = errors.New("invalid_repository_name")
	errPage      = errors.New("invalid_page")
	errConfirm   = errors.New("confirmation_required")
	errOutput    = errors.New("output_error")
)
