// Package cli implements ragctl. All daemon access goes through the admin socket.
package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"rag.local/nas/internal/i18n"
	"rag.local/nas/internal/redact"
	"rag.local/nas/pkg/adminapi"
)

// ragctl exit codes follow ADMIN_CLI_SPEC §1. Status uses four of them; user
// and token commands also use exitConflict for 409 replies.
const (
	exitRuntime     = 1
	exitArgument    = 2
	exitPermission  = 3
	exitConflict    = 4
	exitUnavailable = 5
)

// defaultLanguage is used when nothing explicit, no preference and no system
// locale selects a language (language_spec §2).
const defaultLanguage = "zh-Hant"

type failure struct {
	exit    int
	code    string
	message string
}

func (f *failure) Error() string { return f.message }

// detailFailure is a daemon refusal that carried structured details, such as
// the occupancy behind quota_in_use. The text message already names them;
// Run adds them to the --json error. It unwraps so Run keeps the exit code.
type detailFailure struct {
	*failure
	details map[string]any
}

func (d *detailFailure) Unwrap() error { return d.failure }

// cli carries the parsed global flags, the selected language and the output
// streams shared by all commands. Flags are bound to its fields before
// Execute, so commands read them only from inside RunE; lang and choice are
// fixed before the command tree is built, so every command is constructed
// and every Cobra message is rendered in it.
type cli struct {
	socket string
	asJSON bool
	lang   string
	choice languageChoice
	out    io.Writer
	errOut io.Writer
}

// t renders one catalog message in the language of this run. Other args are
// alternating parameter names and values.
func (c *cli) t(key string, args ...any) string { return i18n.Text(c.lang, key, args...) }

// checkSocket rejects an empty --socket before any request is built; a dial
// to "" would otherwise be reported as an unreachable daemon.
func (c *cli) checkSocket() error {
	if c.socket == "" {
		return &failure{exitArgument, "invalid_argument", c.t("cli.error.socket_empty")}
	}
	return nil
}

// writeJSON emits v as one JSON document under --json.
func (c *cli) writeJSON(v any) error {
	if err := json.NewEncoder(c.out).Encode(v); err != nil {
		return &failure{exitRuntime, "output_error", c.t("cli.error.output")}
	}
	return nil
}

func Run(args []string, out, errOut io.Writer) int {
	c := &cli{out: out, errOut: errOut}
	// Select the language before building the tree that will execute and
	// display help. Selection never executes a command or contacts ragd.
	if err := c.selectLanguage(args); err != nil {
		return c.exit(err)
	}
	asJSON := c.asJSON
	root := c.commandTree()
	c.asJSON = asJSON // BoolVar resets the bound field to its default when the flag is declared
	root.SetOut(out)
	root.SetErr(errOut)
	root.SetArgs(args)
	// Cobra's Find reports an unknown top-level command through an English
	// error before any command runs; the same case is detected here.
	if found, rest, err := root.Find(args); err != nil && found == root {
		typed := firstPositional(rest, root)
		return c.exit(&failure{exitArgument, "invalid_argument", c.t("cli.error.unknown_command", "name", typed, "command", root.CommandPath(), "suggestions", strings.Join(root.SuggestionsFor(typed), "\n\t"))})
	}
	return c.exit(root.Execute())
}

// exit renders a failure in the run's language: one JSON envelope on stdout
// or one redacted line on stderr, with the exit code the failure prescribes.
func (c *cli) exit(err error) int {
	if err == nil {
		return 0
	}
	var f *failure
	if !errors.As(err, &f) {
		f = &failure{exitArgument, "invalid_argument", c.t("common.unknown")}
	}
	message := redact.Bearer(f.message)
	if c.asJSON {
		reply := &adminapi.Error{Code: f.code, Message: message}
		var d *detailFailure
		if errors.As(err, &d) {
			reply.Details = d.details
		}
		if err := json.NewEncoder(c.out).Encode(adminapi.Response{Error: reply}); err != nil {
			return exitRuntime
		}
	} else {
		fmt.Fprintln(c.diagnostics(), message)
	}
	return f.exit
}

// diagnostics is the error stream Run was given, or stderr when none was.
func (c *cli) diagnostics() io.Writer {
	if c.errOut != nil {
		return c.errOut
	}
	return os.Stderr
}

// commandTree supplies the same flag declarations to execution and to the
// bootstrap's rare lookup of a flag followed by another flag-shaped word.
func (c *cli) commandTree() *cobra.Command {
	root := c.rootCommand()
	root.AddCommand(c.statusCommand(), c.userCommand(), c.tokenCommand(), c.quotaCommand(), c.storageCommand(), c.repoCommand(), c.txCommand(), c.jobCommand(), c.gcCommand(), c.verifyCommand(), c.reconcileCommand(), c.backupCommand(), c.doctorCommand(), c.auditCommand(), c.configCommand(), c.languageCommand())
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetUsageFunc(c.usage)
	root.SetHelpFunc(c.help)
	root.SetHelpCommand(c.helpCommand())
	root.SetFlagErrorFunc(c.flagError)
	root.InitDefaultHelpCmd() // attaches the help command before Find and localize run
	c.localize(root)
	return root
}

// rootCommand builds the tree root with the global flags. The --language
// flag is declared here only so Cobra accepts it wherever a persistent flag
// may appear; its value was already consumed by selectLanguage.
func (c *cli) rootCommand() *cobra.Command {
	root := &cobra.Command{
		Use: "ragctl", Short: c.t("cli.root.short"),
		SilenceUsage: true, SilenceErrors: true,
	}
	root.PersistentFlags().StringVar(&c.socket, "socket", adminapi.DefaultSocket, c.t("cli.flag.socket", "value", adminapi.DefaultSocket))
	root.PersistentFlags().BoolVar(&c.asJSON, "json", false, c.t("cli.flag.json"))
	root.PersistentFlags().String("language", "", c.t("cli.flag.language"))
	return root
}

// localize teaches every command the run's language: the help flag Cobra
// would otherwise describe in English, and a wrapper around positional
// validators so a library arity refusal is not shown in English. Root keeps
// Cobra's own nil validator because Find relies on it to report an unknown
// command.
func (c *cli) localize(cmd *cobra.Command) {
	if cmd.Args != nil && cmd.HasParent() && len(cmd.ValidArgs) == 0 {
		cmd.Args = c.localizedArgs(cmd, cmd.Args)
	}
	cmd.InitDefaultHelpFlag()
	if f := cmd.Flags().Lookup("help"); f != nil {
		f.Usage = c.t("cli.flag.help", "command", cmd.Name())
	}
	for _, sub := range cmd.Commands() {
		c.localize(sub)
	}
}

// localizedArgs keeps a validator's own *failure (a content check the
// command rendered itself) and replaces anything else: in this tree that is
// a cobra arity validator, whose English text would otherwise leak. The
// command's usage line says what it expects.
func (c *cli) localizedArgs(cmd *cobra.Command, check cobra.PositionalArgs) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		err := check(cmd, args)
		var f *failure
		if err == nil || errors.As(err, &f) {
			return err
		}
		return &failure{exitArgument, "invalid_argument", c.t("cli.error.arguments", "command", cmd.CommandPath(), "received", len(args), "usage", c.useLine(cmd))}
	}
}

// usageSlots are the explanatory placeholders of the declared Use texts,
// each with the catalog key that names it for the reader; the English
// catalog spells them exactly as declared. Any other bracketed word in a
// Use text — a command or flag name, the literal state alternatives of
// job list — is spelled as accepted on the command line and kept.
var usageSlots = map[string]string{
	"backup_id":  "cli.usage.slot.backup_id",
	"dir":        "cli.usage.slot.dir",
	"duration":   "cli.usage.slot.duration",
	"job_id":     "cli.usage.slot.job_id",
	"language":   "cli.usage.slot.language",
	"n":          "cli.usage.slot.n",
	"path":       "cli.usage.slot.path",
	"repo":       "cli.usage.slot.repo",
	"scopes":     "cli.usage.slot.scopes",
	"session_id": "cli.usage.slot.session_id",
	"size":       "cli.usage.slot.size",
	"state":      "cli.usage.slot.state",
	"time":       "cli.usage.slot.time",
	"token_id":   "cli.usage.slot.token_id",
	"type":       "cli.usage.slot.type",
	"user":       "cli.usage.slot.user",
	"username":   "cli.usage.slot.username",
}

// usageTypes name the display types pflag derives from a flag's value type
// when its description gives no placeholder; a type not listed keeps pflag's
// word. ragctl declares string and bool flags only.
var usageTypes = map[string]string{"string": "cli.usage.type.string"}

// localizeUse renders a declared Use text with every explanatory placeholder
// in the run's language: a <name> span, or a [name] bracket around one slot.
// A bracket that opens an optional group, such as [--flag <slot>], is kept
// and only the slot inside it is rendered. The input is the declared syntax,
// never a translated sentence, so nothing else in it changes.
func (c *cli) localizeUse(use string) string {
	var out strings.Builder
	for {
		i := strings.IndexAny(use, "<[")
		if i < 0 {
			out.WriteString(use)
			return out.String()
		}
		out.WriteString(use[:i])
		rest := use[i+1:]
		if use[i] == '[' {
			if j := strings.IndexByte(rest, ']'); j > 0 && !strings.ContainsAny(rest[:j], " \t<[") && usageSlots[rest[:j]] != "" {
				out.WriteString("[" + c.slot(rest[:j]) + "]")
				use = rest[j+1:]
				continue
			}
			out.WriteByte('[')
			use = rest
			continue
		}
		j := strings.IndexByte(rest, '>')
		if j < 0 {
			out.WriteString(use[i:])
			return out.String()
		}
		out.WriteString("<" + c.slot(rest[:j]) + ">")
		use = rest[j+1:]
	}
}

// slot names one placeholder of a Use text in the run's language; a name
// the catalog does not list is spelled as declared.
func (c *cli) slot(name string) string {
	if key, ok := usageSlots[name]; ok {
		return c.t(key)
	}
	return name
}

// usageType names the placeholder pflag shows for a flag's value type.
func (c *cli) usageType(name string) string {
	if key, ok := usageTypes[name]; ok {
		return c.t(key)
	}
	return name
}

// useLine is Cobra's UseLine with the placeholders and the optional-flags
// word in the run's language. It reads the same public fields, and a Use
// text that already says [flags] is left as the author wrote it.
func (c *cli) useLine(cmd *cobra.Command) string {
	line := c.localizeUse(strings.Replace(cmd.Use, cmd.Name(), cmd.DisplayName(), 1))
	if parent := cmd.Parent(); parent != nil {
		line = parent.CommandPath() + " " + line
	}
	placeholder := c.t("cli.usage.optional_flags")
	if cmd.HasAvailableFlags() && !cmd.DisableFlagsInUseLine && !strings.Contains(line, placeholder) && !strings.Contains(line, "[flags]") {
		line += " " + placeholder
	}
	return line
}

// exactArgs is cobra.ExactArgs with a localized refusal.
func (c *cli) exactArgs(n int) cobra.PositionalArgs {
	return func(_ *cobra.Command, args []string) error {
		if len(args) != n {
			return &failure{exitArgument, "invalid_argument", c.t("cli.error.exact", "count", n, "received", len(args))}
		}
		return nil
	}
}

// noArgs is cobra.NoArgs with a localized refusal.
func (c *cli) noArgs() cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) > 0 {
			return &failure{exitArgument, "invalid_argument", c.t("cli.error.no_args", "command", cmd.CommandPath(), "received", len(args))}
		}
		return nil
	}
}

// maxEcho bounds how much of a value the user typed may be repeated.
const maxEcho = 64

// flagError maps pflag's typed parse errors to the run's language. A typed
// value is repeated only when it is short and printable; pflag's own
// message and Go's conversion text are never shown.
func (c *cli) flagError(_ *cobra.Command, err error) error {
	var (
		notExist *pflag.NotExistError
		required *pflag.ValueRequiredError
		syntax   *pflag.InvalidSyntaxError
		value    *pflag.InvalidValueError
	)
	invalid := func(message string) error {
		return &failure{exitArgument, "invalid_argument", message}
	}
	switch {
	case errors.As(err, &notExist):
		if sh := notExist.GetSpecifiedShortnames(); sh != "" {
			return invalid(c.t("cli.error.unknown_shorthand", "letter", notExist.GetSpecifiedName(), "shorthands", sh))
		}
		return invalid(c.t("cli.error.unknown_flag", "flag", notExist.GetSpecifiedName()))
	case errors.As(err, &required):
		if sh := required.GetSpecifiedShortnames(); sh != "" {
			return invalid(c.t("cli.error.needs_argument_short", "letter", required.GetSpecifiedName(), "shorthands", sh))
		}
		return invalid(c.t("cli.error.needs_argument", "flag", required.GetSpecifiedName()))
	case errors.As(err, &syntax):
		return invalid(c.t("cli.error.bad_syntax", "flag", syntax.GetSpecifiedFlag()))
	case errors.As(err, &value):
		return invalid(c.t("cli.error.invalid_flag_value", "flag", "--"+value.GetFlag().Name, "value", printable(value.GetValue())))
	}
	return err
}

// printable returns s when it is short and made of visible ASCII, so a
// pasted secret or a control sequence is not repeated back; a bearer token
// is redacted because success paths do not pass through exit.
func printable(s string) string {
	if len(s) > maxEcho {
		return "…"
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return "…"
		}
	}
	return redact.Bearer(s)
}

// helpCommand replaces Cobra's default help command so its description and
// its unknown-topic message follow the run's language.
func (c *cli) helpCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "help " + c.t("cli.usage.command"),
		Short: c.t("cli.help.short"),
		Long:  c.t("cli.help.long", "command", "ragctl"),
		ValidArgsFunction: func(h *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
			target, _, err := h.Root().Find(args)
			if err != nil || target == nil {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
			var completions []cobra.Completion
			for _, sub := range target.Commands() {
				if (sub.IsAvailableCommand() || sub == h) && strings.HasPrefix(sub.Name(), toComplete) {
					completions = append(completions, cobra.CompletionWithDesc(sub.Name(), sub.Short))
				}
			}
			return completions, cobra.ShellCompDirectiveNoFileComp
		},
		Run: func(cmd *cobra.Command, args []string) {
			target, rest, err := cmd.Root().Find(args)
			if target == nil || err != nil || (len(rest) > 0 && target.HasSubCommands()) {
				cmd.Println(c.t("cli.help.unknown_topic", "topic", printable(strings.Join(args, " "))))
				_ = cmd.Root().Usage()
				return
			}
			target.InitDefaultHelpFlag()
			target.InitDefaultVersionFlag()
			_ = target.Help()
		},
	}
}

// help prints a command's description and usage the way Cobra's default help
// template does, with the headings chosen by usage.
func (c *cli) help(cmd *cobra.Command, _ []string) {
	cmd.InitDefaultHelpFlag()
	text := cmd.Long
	if text == "" {
		text = cmd.Short
	}
	w := cmd.OutOrStdout()
	if text != "" {
		fmt.Fprintln(w, strings.TrimRightFunc(text, unicode.IsSpace))
		fmt.Fprintln(w)
	}
	if cmd.Runnable() || cmd.HasSubCommands() {
		fmt.Fprint(w, cmd.UsageString())
	}
}

// usage renders the usage block with the layout Cobra's template produces,
// so flag and command alignment is unchanged, with the headings and the
// trailing hint in the run's language.
func (c *cli) usage(cmd *cobra.Command) error {
	w := cmd.OutOrStderr()
	fmt.Fprint(w, c.t("cli.usage.title"))
	if cmd.Runnable() {
		fmt.Fprintf(w, "\n  %s", c.useLine(cmd))
	}
	if cmd.HasAvailableSubCommands() {
		fmt.Fprintf(w, "\n  %s %s", cmd.CommandPath(), c.t("cli.usage.command"))
	}
	if len(cmd.Aliases) > 0 {
		fmt.Fprintf(w, "\n\n%s\n  %s", c.t("cli.usage.aliases"), cmd.NameAndAliases())
	}
	if cmd.HasExample() {
		fmt.Fprintf(w, "\n\n%s\n%s", c.t("cli.usage.examples"), cmd.Example)
	}
	if cmd.HasAvailableSubCommands() {
		c.usageCommands(w, cmd)
	}
	if cmd.HasAvailableLocalFlags() {
		fmt.Fprintf(w, "\n\n%s\n%s", c.t("cli.usage.flags"), strings.TrimRightFunc(c.flagUsages(cmd.LocalFlags()), unicode.IsSpace))
	}
	if cmd.HasAvailableInheritedFlags() {
		fmt.Fprintf(w, "\n\n%s\n%s", c.t("cli.usage.global_flags"), strings.TrimRightFunc(c.flagUsages(cmd.InheritedFlags()), unicode.IsSpace))
	}
	if cmd.HasHelpSubCommands() {
		fmt.Fprintf(w, "\n\n%s", c.t("cli.usage.additional"))
		for _, sub := range cmd.Commands() {
			if sub.IsAdditionalHelpTopicCommand() {
				fmt.Fprintf(w, "\n  %s %s", rpad(sub.CommandPath(), sub.CommandPathPadding()), sub.Short)
			}
		}
	}
	if cmd.HasAvailableSubCommands() {
		fmt.Fprintf(w, "\n\n%s", c.t("cli.usage.more", "command", cmd.CommandPath()))
	}
	fmt.Fprintln(w)
	return nil
}

func (c *cli) usageCommands(w io.Writer, cmd *cobra.Command) {
	cmds := cmd.Commands()
	listed := func(sub *cobra.Command) bool { return sub.IsAvailableCommand() || sub.Name() == "help" }
	if len(cmd.Groups()) == 0 {
		fmt.Fprintf(w, "\n\n%s", c.t("cli.usage.available"))
		for _, sub := range cmds {
			if listed(sub) {
				fmt.Fprintf(w, "\n  %s %s", rpad(sub.Name(), sub.NamePadding()), sub.Short)
			}
		}
		return
	}
	for _, group := range cmd.Groups() {
		fmt.Fprintf(w, "\n\n%s", group.Title)
		for _, sub := range cmds {
			if sub.GroupID == group.ID && listed(sub) {
				fmt.Fprintf(w, "\n  %s %s", rpad(sub.Name(), sub.NamePadding()), sub.Short)
			}
		}
	}
	if !cmd.AllChildCommandsHaveGroup() {
		fmt.Fprintf(w, "\n\n%s", c.t("cli.usage.additional"))
		for _, sub := range cmds {
			if sub.GroupID == "" && listed(sub) {
				fmt.Fprintf(w, "\n  %s %s", rpad(sub.Name(), sub.NamePadding()), sub.Short)
			}
		}
	}
}

// flagUsages aligns localized type names beside their full descriptions.
func (c *cli) flagUsages(flags *pflag.FlagSet) string {
	type row struct{ prefix, text string }
	var rows []row
	width := 0
	flags.VisitAll(func(f *pflag.Flag) {
		if f.Hidden {
			return
		}
		name, usage := pflag.UnquoteUsage(f)
		prefix := fmt.Sprintf("      --%s", f.Name)
		if f.Shorthand != "" && f.ShorthandDeprecated == "" {
			prefix = fmt.Sprintf("  -%s, --%s", f.Shorthand, f.Name)
		}
		if name != "" {
			prefix += " " + c.usageType(name)
		}
		prefix += optionalValue(f)
		if w := i18n.DisplayWidth(prefix); w > width {
			width = w
		}
		rows = append(rows, row{prefix, usage})
	})
	var out strings.Builder
	indent := strings.Repeat(" ", width+3)
	for _, r := range rows {
		fmt.Fprintln(&out, r.prefix, strings.Repeat(" ", width-i18n.DisplayWidth(r.prefix)+1), strings.ReplaceAll(r.text, "\n", "\n"+indent))
	}
	return out.String()
}

// optionalValue is pflag's "[=value]" suffix for a flag that may be given
// without a value; the implicit true of a bool and +1 of a count are not shown.
func optionalValue(f *pflag.Flag) string {
	switch {
	case f.NoOptDefVal == "", f.NoOptDefVal == "true" && isBool(f), f.NoOptDefVal == "+1" && f.Value.Type() == "count":
		return ""
	case f.Value.Type() == "string":
		return "[=\"" + f.NoOptDefVal + "\"]"
	}
	return "[=" + f.NoOptDefVal + "]"
}

func isBool(f *pflag.Flag) bool {
	_, ok := f.Value.(interface{ IsBoolFlag() bool })
	return ok
}

// rpad pads s with spaces on the right to width runes, as Cobra's template does.
func rpad(s string, width int) string { return fmt.Sprintf("%-*s", width, s) }

// firstPositional returns the first argument Cobra would treat as a command
// name rather than a flag, following the rules its Find applies.
func firstPositional(args []string, cmd *cobra.Command) string {
	cmd.LocalFlags()
	flags := cmd.Flags()
	for len(args) > 0 {
		s := args[0]
		args = args[1:]
		switch {
		case s == "--":
			return ""
		case strings.HasPrefix(s, "--") && !strings.Contains(s, "=") && !hasNoOptDefVal(s[2:], flags):
			fallthrough
		case strings.HasPrefix(s, "-") && !strings.Contains(s, "=") && len(s) == 2 && !hasShortNoOptDefVal(s[1:], flags):
			if len(args) <= 1 {
				return ""
			}
			args = args[1:]
		case s != "" && !strings.HasPrefix(s, "-"):
			return s
		}
	}
	return ""
}

func hasNoOptDefVal(name string, flags *pflag.FlagSet) bool {
	f := flags.Lookup(name)
	return f != nil && f.NoOptDefVal != ""
}

func hasShortNoOptDefVal(name string, flags *pflag.FlagSet) bool {
	if len(name) == 0 {
		return false
	}
	f := flags.ShorthandLookup(name[:1])
	return f != nil && f.NoOptDefVal != ""
}
