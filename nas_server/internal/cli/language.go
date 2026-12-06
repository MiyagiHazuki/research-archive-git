package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/BurntSushi/toml"
	"github.com/spf13/cobra"
	"rag.local/nas/internal/i18n"
	"rag.local/nas/internal/redact"
	"rag.local/nas/pkg/adminapi"
)

// Preferences are per Linux user (language_spec §2): the language key of
// $XDG_CONFIG_HOME/ragctl/config.toml, or ~/.config/ragctl/config.toml when
// XDG_CONFIG_HOME is unset or relative. Nothing here is ever sent to ragd.
const (
	languageEnv    = "RAGCTL_LANGUAGE"
	maxPrefSize    = 64 << 10
	preferencesRel = "ragctl/config.toml"
	fallbackPath   = "~/.config/" + preferencesRel
)

// localeVariables are consulted in this order for the system locale; the
// first non-empty one decides, even when it matches no catalog.
var localeVariables = [...]string{"LC_ALL", "LC_MESSAGES", "LANG"}

// languages are the offered setting values in the order of language_spec §1.
var languages = [...]string{"zh-Hant", "zh-Hans", "en"}

// languageChoice records how this run's language was chosen and what the
// preference file holds, so `language get` can report both. Source and note
// values are stable machine identifiers; the text comes from the catalog.
type languageChoice struct {
	lang   string // setting value in effect
	source string // flag | env | file | locale | default
	from   string // raw input behind source: the file path or the locale
	path   string // preference file, "" when no home directory is known
}

// preferenceError says why the preferences file could not be used. reason is
// a stable classification; the underlying error is never shown.
type preferenceError struct {
	reason     string
	permission bool
	err        error
}

func (e *preferenceError) Error() string { return e.reason }
func (e *preferenceError) Unwrap() error { return e.err }

// selectLanguage applies the §2 precedence: --language, RAGCTL_LANGUAGE,
// the file, the first non-empty locale variable, then the default. An
// explicit value that no catalog can show fails before any command runs and
// leaves the preference untouched; a retired value in the file is skipped.
// --json is read here too so that an early failure already follows it.
func (c *cli) selectLanguage(args []string) error {
	c.choice = languageChoice{path: preferencesPath()}
	flags, asJSON := displayFlags(args)
	c.asJSON = asJSON
	env := os.Getenv(languageEnv)
	envLang, envOK := i18n.Canonical(env)
	var last string
	for _, value := range flags {
		lang, ok := i18n.Canonical(value)
		if !ok {
			if envOK {
				c.choose("env", envLang, "")
			}
			return c.unsupportedLanguage(value)
		}
		last = lang
	}
	if last != "" {
		c.choose("flag", last, "")
	}
	if env != "" && !envOK {
		return c.unsupportedLanguage(env)
	}
	if last == "" && envOK {
		c.choose("env", envLang, "")
	}
	c.follow()
	return nil
}

// Complete the fallback chain if validation did not select a language in
// which to describe the refusal.
func (c *cli) unsupportedLanguage(value string) error {
	c.follow()
	return &failure{exitArgument, "unsupported_language", c.t("cli.language.unsupported", "value", printable(value))}
}

// follow continues the chain with the file, the system locale and the
// default; it never overrides a language already chosen.
func (c *cli) follow() {
	if c.choice.source != "" {
		return
	}
	if stored, note, err := c.inspectStored(); err == nil && stored != nil && note == "" {
		c.choose("file", *stored, c.choice.path)
		return
	}
	for _, name := range localeVariables {
		if value := os.Getenv(name); value != "" {
			if lang, ok := i18n.SystemLocale(value); ok {
				c.choose("locale", lang, value)
			} else {
				c.choose("default", defaultLanguage, "")
			}
			return
		}
	}
	c.choose("default", defaultLanguage, "")
}

// inspectStored reads the language key of the file: the value when it names
// an offered language, otherwise the reason it was skipped (stale,
// not_string, unprintable). A value that is not a short printable tag is
// never echoed back.
func (c *cli) inspectStored() (*string, string, error) {
	values, err := readPreferences(c.choice.path)
	if err != nil || values == nil {
		return nil, "", err
	}
	v, present := values["language"]
	if !present {
		return nil, "", nil
	}
	stored, isString := v.(string)
	if !isString {
		return nil, "not_string", nil
	}
	if lang, ok := i18n.Canonical(stored); ok {
		return &lang, "", nil // report a canonical value without rewriting the file
	}
	if !printableTag(stored) {
		return nil, "unprintable", nil
	}
	return &stored, "stale", nil
}

func (c *cli) choose(source, lang, from string) {
	c.lang, c.choice.source, c.choice.from = lang, source, from
}

// displayFlags retains every explicit language for preflight validation and
// the final JSON setting for diagnostics. Cobra handles other options. Only
// consult its flag declarations when an operand looks like an option (even
// "--"); ordinary calls need no probe.
func displayFlags(args []string) (languages []string, asJSON bool) {
	var cmd *cobra.Command
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		name, value, attached := strings.Cut(arg, "=")
		switch name {
		case "--language":
			if !attached {
				if i+1 == len(args) {
					continue
				}
				i++
				value = args[i]
			}
			languages = append(languages, value)
		case "--json":
			if !attached {
				asJSON = true
			} else if v, err := strconv.ParseBool(value); err == nil {
				asJSON = v
			}
		default:
			if attached || !strings.HasPrefix(name, "--") || i+1 == len(args) || !strings.HasPrefix(args[i+1], "-") {
				continue
			}
			if cmd == nil {
				// A separate receiver keeps flag default bindings off the real CLI.
				tree := (&cli{lang: "en"}).commandTree()
				cmd, _, _ = tree.Find(args)
				if cmd == nil {
					cmd = tree
				}
			}
			if f := cmd.Flag(name[2:]); f != nil && f.NoOptDefVal == "" {
				i++ // pflag consumes the next word verbatim
			}
		}
	}
	return
}

// preferencesPath is the per-user file: XDG_CONFIG_HOME when it is an
// absolute path, otherwise ~/.config; "" when no home is known.
func preferencesPath() string {
	if dir := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, preferencesRel)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".config", preferencesRel)
}

// displayPath supplies a readable default when the home directory is unavailable.
func (c *cli) displayPath() string {
	if c.choice.path == "" {
		return fallbackPath
	}
	return c.choice.path
}

// readPreferences decodes the file into every key it holds. A missing file
// is fs.ErrNotExist so callers can tell it from a broken one. The type is
// checked before any read and the open never blocks, so a FIFO or device at
// the path cannot hang an offline command.
func readPreferences(path string) (map[string]any, error) {
	if path == "" {
		return nil, &preferenceError{reason: "cannot_read", err: fs.ErrNotExist}
	}
	if info, err := os.Stat(path); err != nil {
		return nil, readPreferenceError(err)
	} else if !info.Mode().IsRegular() {
		return nil, notRegular(info.Mode())
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, readPreferenceError(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, readPreferenceError(err)
	}
	if !info.Mode().IsRegular() { // the path may have changed since Stat
		return nil, notRegular(info.Mode())
	}
	data, err := io.ReadAll(io.LimitReader(f, maxPrefSize+1))
	if err != nil {
		return nil, readPreferenceError(err)
	}
	if len(data) > maxPrefSize {
		return nil, &preferenceError{reason: "oversized", err: fmt.Errorf("%d bytes", len(data))}
	}
	var values map[string]any
	if _, err := toml.Decode(string(data), &values); err != nil {
		return nil, &preferenceError{reason: "syntax", err: err}
	}
	return values, nil
}

func notRegular(mode fs.FileMode) error {
	return &preferenceError{reason: "not_regular", err: fmt.Errorf("mode %s", mode)}
}

func readPreferenceError(err error) error {
	permission := errors.Is(err, fs.ErrPermission)
	return &preferenceError{reason: "cannot_read", permission: permission, err: err}
}

// writePreferences rewrites the file with language set to value, or removed
// when value is "", keeping every other key. A symbolic link or a
// non-regular file at the path is refused rather than replaced.
func (c *cli) writePreferences(value string) error {
	path := c.choice.path
	if path == "" {
		return &failure{exitRuntime, "preferences_write_failed", c.t("cli.language.no_home")}
	}
	values, err := readPreferences(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return c.preferenceFailure(err)
	}
	if values == nil {
		values = map[string]any{}
	}
	if value == "" {
		delete(values, "language")
	} else {
		values["language"] = value
	}
	text, ok := encodePreferences(values)
	if !ok {
		return c.writeFailure("cannot_parse", nil)
	}
	// Apply the reader's byte limit to the final TOML, including growth from
	// quoting and table formatting, before creating or replacing anything.
	if len(text) > maxPrefSize {
		return c.writeFailure("oversized", nil)
	}
	if err := c.refuseTarget(path); err != nil {
		return err
	}
	reason, err := atomicWrite(path, text)
	return c.writeFailure(reason, err)
}

// encodePreferences renders values and proves the text decodes back to the
// same document, so a value the encoder cannot represent never replaces
// the file.
func encodePreferences(values map[string]any) (string, bool) {
	var buf, again bytes.Buffer
	var check map[string]any
	if toml.NewEncoder(&buf).Encode(values) != nil {
		return "", false
	}
	if _, err := toml.Decode(buf.String(), &check); err != nil || toml.NewEncoder(&again).Encode(check) != nil || again.String() != buf.String() {
		return "", false
	}
	return buf.String(), true
}

// refuseTarget rejects a symbolic link or a non-regular file at path.
func (c *cli) refuseTarget(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return c.writeFailure("cannot_read", err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return &failure{exitArgument, "invalid_preferences", c.t("cli.language.symlink", "path", path)}
	}
	if !info.Mode().IsRegular() {
		return c.writeFailure("not_regular", nil)
	}
	return nil
}

// atomicWrite puts text at path through a private temporary file in the same
// directory and a rename, so a crash leaves either the old or the new file.
// It returns a catalog reason and the error when it fails.
func atomicWrite(path, text string) (string, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "missing_dir", err
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return "missing_dir", fs.ErrInvalid
	}
	tmp, err := os.CreateTemp(dir, ".config-*.toml")
	if err != nil {
		return "cannot_write", err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(text); err != nil {
		_ = tmp.Close()
		return "cannot_write", err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "cannot_write", err
	}
	if err := tmp.Close(); err != nil {
		return "cannot_write", err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return "cannot_write", err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return "cannot_write", err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return "", nil
}

// writeFailure is how set and reset report a problem with the file:
// permission is exit 3, anything else is a runtime error. Only catalog
// reasons are shown, never the raw error.
func (c *cli) writeFailure(reason string, err error) error {
	if reason == "" {
		return nil
	}
	if errors.Is(err, fs.ErrPermission) {
		return &failure{exitPermission, "permission_denied", c.prefMessage("write", "permission_denied")}
	}
	return &failure{exitRuntime, "preferences_write_failed", c.prefMessage("write", reason)}
}

// Each operation and reason selects a whole sentence. The classifications
// come from the local file reader/writer; neither user input nor error text
// is used as a catalog key.
func (c *cli) prefMessage(op, reason string) string {
	key := "cli.language." + op + "." + reason
	if reason == "oversized" {
		return c.t(key, "path", c.displayPath(), "limit", maxPrefSize)
	}
	return c.t(key, "path", c.displayPath())
}

func (c *cli) preferenceFailure(err error) error {
	var p *preferenceError
	if !errors.As(err, &p) {
		return &failure{exitRuntime, "preferences_write_failed", c.prefMessage("read", "cannot_read")}
	}
	if p.permission {
		return &failure{exitPermission, "permission_denied", c.prefMessage("read", "permission_denied")}
	}
	return &failure{exitArgument, "invalid_preferences", c.prefMessage("read", p.reason)}
}

// languageCommand builds `ragctl language`: list, get, set and reset. All
// of it is offline: nothing here opens the admin socket.
func (c *cli) languageCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use: "language", Short: c.t("cli.language.short"),
		Long: c.t("cli.language.long", "path", c.displayPath()),
		Args: c.noArgs(),
		RunE: func(*cobra.Command, []string) error {
			return &failure{exitArgument, "invalid_argument", c.t("cli.language.subcommand")}
		},
	}
	cmd.AddCommand(c.languageListCommand(), c.languageGetCommand(), c.languageSetCommand(), c.languageResetCommand())
	return cmd
}

// languageInfo is one offered language. Name is the language's own name and
// is never translated, so a user can always switch back.
type languageInfo struct {
	Setting string `json:"setting"`
	Name    string `json:"name"`
}

type languageList struct {
	Languages []languageInfo `json:"languages"`
	Current   string         `json:"current"`
	Source    string         `json:"source"`
}

func (c *cli) languageListCommand() *cobra.Command {
	return &cobra.Command{
		Use: "list", Short: c.t("cli.language.list.short"), Args: c.noArgs(),
		RunE: func(*cobra.Command, []string) error {
			list := languageList{Languages: []languageInfo{}, Current: c.lang, Source: c.choice.source}
			for _, lang := range languages {
				list.Languages = append(list.Languages, languageInfo{Setting: lang, Name: c.t("cli.language.name." + lang)})
			}
			if c.asJSON {
				return c.writeJSON(adminapi.Envelope[languageList]{OK: true, Data: &list})
			}
			for _, lang := range list.Languages {
				if err := c.printLine(rpad(lang.Setting, 8) + lang.Name); err != nil {
					return err
				}
			}
			return c.printLine(c.currentLine())
		},
	}
}

// languageState is what `language get` reports: the stored value (null when
// unset or unusable), the language of this run and where it came from.
type languageState struct {
	Stored  *string `json:"stored"`
	Current string  `json:"current"`
	Source  string  `json:"source"`
	Path    string  `json:"path"`
	Note    string  `json:"note,omitempty"`
}

// languageWrite is what `set` and `reset` report.
type languageWrite struct {
	Stored *string `json:"stored"`
	Path   string  `json:"path"`
}

func (c *cli) languageGetCommand() *cobra.Command {
	return &cobra.Command{
		Use: "get", Short: c.t("cli.language.get.short"), Args: c.noArgs(),
		RunE: func(*cobra.Command, []string) error {
			stored, note, err := c.inspectStored()
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return c.preferenceFailure(err)
			}
			state := languageState{Stored: stored, Current: c.lang, Source: c.choice.source, Path: redact.Bearer(c.choice.path), Note: note}
			if c.asJSON {
				return c.writeJSON(adminapi.Envelope[languageState]{OK: true, Data: &state})
			}
			if err := c.printLine(c.storedLine(state.Stored)); err != nil {
				return err
			}
			if note := c.noteLine(state); note != "" {
				if err := c.printLine(note); err != nil {
					return err
				}
			}
			return c.printLine(c.currentLine())
		},
	}
}

func (c *cli) languageSetCommand() *cobra.Command {
	return &cobra.Command{
		Use: "set <language>", Short: c.t("cli.language.set.short"),
		Long: c.t("cli.language.set.long", "path", c.displayPath()),
		Args: c.exactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			lang, ok := i18n.Canonical(args[0])
			if !ok {
				return &failure{exitArgument, "unsupported_language", c.t("cli.language.unsupported", "value", printable(args[0]))}
			}
			if err := c.writePreferences(lang); err != nil {
				return err
			}
			return c.reportWrite(&lang)
		},
	}
}

func (c *cli) languageResetCommand() *cobra.Command {
	return &cobra.Command{
		Use: "reset", Short: c.t("cli.language.reset.short"),
		Long: c.t("cli.language.reset.long", "path", c.displayPath()),
		Args: c.noArgs(),
		RunE: func(*cobra.Command, []string) error {
			if err := c.writePreferences(""); err != nil {
				return err
			}
			return c.reportWrite(nil)
		},
	}
}

func (c *cli) reportWrite(stored *string) error {
	if c.asJSON {
		return c.writeJSON(adminapi.Envelope[languageWrite]{OK: true, Data: &languageWrite{Stored: stored, Path: redact.Bearer(c.choice.path)}})
	}
	if stored == nil {
		return c.printLine(c.t("cli.language.reset.done"))
	}
	return c.printLine(c.t("cli.language.set.done", "language", *stored))
}

// printableTag reports whether a stored value is short, visible ASCII and
// safe to echo; the preference file is the user's, but output is not.
func printableTag(s string) bool { return s != "" && printable(s) == s }

func (c *cli) storedLine(stored *string) string {
	if stored == nil {
		return c.t("cli.language.stored.none")
	}
	return c.t("cli.language.stored", "language", *stored)
}

// noteLine explains a stored value that was skipped; empty when there is none.
func (c *cli) noteLine(state languageState) string {
	switch state.Note {
	case "stale":
		return c.t("cli.language.stale", "value", *state.Stored)
	case "not_string":
		return c.t("cli.language.not_string")
	case "unprintable":
		return c.t("cli.language.unprintable")
	}
	return ""
}

func (c *cli) currentLine() string {
	switch c.choice.source {
	case "flag":
		return c.t("cli.language.current.flag", "language", c.lang)
	case "env":
		return c.t("cli.language.current.env", "language", c.lang)
	case "file":
		return c.t("cli.language.current.file", "language", c.lang, "path", c.choice.from)
	case "locale":
		return c.t("cli.language.current.locale", "language", c.lang, "value", printable(c.choice.from))
	}
	return c.t("cli.language.current.default", "language", c.lang)
}
