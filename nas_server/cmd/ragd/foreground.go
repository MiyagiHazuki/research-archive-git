package main

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"rag.local/nas/internal/config"
	"rag.local/nas/internal/i18n"
	"rag.local/nas/internal/redact"
)

// ragd's own diagnostics follow the system it runs on: the first non-empty of
// LC_ALL, LC_MESSAGES and LANG decides, even when it names a language no
// catalog can show, and English is used when nothing is set or nothing
// matches (language spec §5). An administrator's ragctl preference, the
// per-user file and a NAS account's language never reach the daemon.
var localeVariables = [...]string{"LC_ALL", "LC_MESSAGES", "LANG"}

const defaultLanguage = "en"

func systemLanguage() string {
	for _, name := range localeVariables {
		if value := os.Getenv(name); value != "" {
			if lang, ok := i18n.SystemLocale(value); ok {
				return lang
			}
			return defaultLanguage
		}
	}
	return defaultLanguage
}

// cause is the class of an operating system failure: the stable name the
// record carries and, for the system class, the errno's number its message
// shows. The system's own sentence is never quoted.
type cause struct {
	class string
	errno int
}

// systemCause is the class of an errno none of the named ones covers; its
// message is the only one that has the number to show.
const systemCause = "system"

// stage names a startup step in the record by its stable name. The sentence
// is the catalog's whole message for that step, keyed by the code and the
// name; the name itself is never worded into a sentence.
type stage string

// startupError is a refusal before or while the service comes up. code names
// the catalog message and args its safe named values, alternating name and
// value: a path, a GID, a mode, an errno class or a state. The underlying
// error stays for errors.Is and is never logged or worded into the message.
type startupError struct {
	code string
	args []any
	err  error
}

func (e *startupError) Error() string { return e.code + ": " + e.err.Error() }
func (e *startupError) Unwrap() error { return e.err }

func fail(code string, err error, args ...any) error {
	return &startupError{code: code, args: args, err: err}
}

// attrs are the record's attributes: the stable code and every named value
// by its stable name (a cause by its class and errno, a stage by its name).
func (e *startupError) attrs() []any {
	out := []any{"code", e.code}
	for i := 0; i+1 < len(e.args); i += 2 {
		name, value := e.args[i], e.args[i+1]
		if c, ok := value.(cause); ok {
			out = append(out, name, c.class)
			if c.errno != 0 {
				out = append(out, "errno", c.errno)
			}
			continue
		}
		if s, ok := value.(stage); ok {
			value = string(s)
		}
		out = append(out, name, value)
	}
	return out
}

// logAttr filters the displayed copy of every structured log field. slog
// visits group members and the message as well. Preserve structured types
// and use only a stable cause class for an error, never its arbitrary text.
func logAttr(_ []string, a slog.Attr) slog.Attr {
	switch a.Value.Kind() {
	case slog.KindString:
		a.Value = slog.StringValue(redact.Bearer(a.Value.String()))
	case slog.KindAny:
		if err, ok := a.Value.Any().(error); ok {
			a.Value = slog.StringValue(causeOf(err).class)
		}
	}
	return a
}

// causeOf names an operating system failure by its errno's class, as the
// configuration loader does; an error without an errno is merely unexpected.
func causeOf(err error) cause {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return cause{class: "unknown"}
	}
	switch {
	case errors.Is(err, os.ErrNotExist):
		return cause{"not_exist", int(errno)}
	case errors.Is(err, os.ErrPermission):
		return cause{"permission_denied", int(errno)}
	case errors.Is(err, syscall.ELOOP):
		return cause{"too_many_links", int(errno)}
	case errors.Is(err, syscall.ENAMETOOLONG):
		return cause{"name_too_long", int(errno)}
	case errors.Is(err, syscall.EIO):
		return cause{"io_error", int(errno)}
	}
	return cause{systemCause, int(errno)}
}

// octal is a file mode as the operator reads it from ls, such as 0775.
func octal(m os.FileMode) string { return fmt.Sprintf("%04o", m.Perm()) }

// text renders the catalog message code in lang with its named values. A
// cause or a stage among them is never worded into the sentence: it selects
// the message of its class, keyed code.class, and the system class alone
// takes the errno. Every language thus reads a whole sentence the catalog
// owns; the record keeps the class, the errno and the step's name.
func text(lang, code string, args ...any) string {
	values := slices.Clone(args)
	for i := 1; i < len(values); i += 2 {
		switch v := values[i].(type) {
		case cause:
			rest := slices.Delete(values, i-1, i+1)
			if v.class == systemCause {
				rest = append(rest, "errno", v.errno)
			}
			return i18n.Text(lang, code+"."+v.class, rest...)
		case stage:
			return i18n.Text(lang, code+"."+string(v), slices.Delete(values, i-1, i+1)...)
		}
	}
	return i18n.Text(lang, code, values...)
}

// maxEcho bounds how much of a token the user typed may be repeated, and
// flagName is the only shape that is repeated: an unknown flag is echoed
// when it could be a mistyped flag name, never when it carries a pasted
// token or any other punctuation, control or non-ASCII character.
const maxEcho = 64

var flagName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func printable(s string) string {
	if len(s) > maxEcho || !flagName.MatchString(s) {
		return "…"
	}
	return s
}

// text is the usage error in lang. A token the parser refused is repeated
// only when printable; a flag's name is always safe; a typed value never is.
func (e *usageError) text(lang string) string {
	switch e.code {
	case "daemon.error.unknown_flag", "daemon.error.bad_syntax":
		return text(lang, e.code, "flag", printable(e.flag))
	case "daemon.error.needs_argument", "daemon.error.invalid_int", "daemon.error.invalid_duration":
		return text(lang, e.code, "flag", e.flag)
	case "daemon.error.positional":
		return text(lang, e.code, "count", e.count)
	}
	return text(lang, e.code)
}

// exit is the code the shipped binary had: 2 for what the flag parser
// refused, 1 for a positional argument or a configuration problem.
func (e *usageError) exit() int {
	if e.code == "daemon.error.positional" {
		return 1
	}
	return 2
}

// refuse reports a rejected command line or settings in lang on stderr and
// returns the exit code. A usage error is followed by the usage; a
// configuration problem by the configuration package's own report, each
// classified diagnostic on its own line under the heading. Only the latter
// two leave a record, with the code and never the error text.
func refuse(err error, lang string, logger *slog.Logger) int {
	var u *usageError
	if errors.As(err, &u) {
		fmt.Fprintln(os.Stderr, u.text(lang))
		fmt.Fprintln(os.Stderr)
		writeUsage(os.Stderr, lang)
		if u.exit() == 2 {
			return 2
		}
		logger.Error("ragd stopped with an error", "code", u.code, "count", u.count)
		return 1
	}
	fmt.Fprintln(os.Stderr, text(lang, "daemon.error.settings"))
	fmt.Fprintln(os.Stderr, config.Describe(lang, err))
	logger.Error("ragd stopped with an error", "code", "daemon.error.settings")
	return 1
}

// writeUsage prints the help in lang: what the daemon does, its one line of
// usage and every flag with its description and default.
func writeUsage(w io.Writer, lang string) {
	fmt.Fprintln(w, text(lang, "daemon.usage.title"))
	fmt.Fprintln(w, "  ragd "+text(lang, "daemon.usage.flags"))
	fmt.Fprintln(w)
	fmt.Fprintln(w, text(lang, "daemon.help.long"))
	fmt.Fprintln(w)
	fmt.Fprintln(w, text(lang, "daemon.usage.flags_heading"))
	cfg := config.Default()
	c := newCommandLine(&cfg, nil)
	type line struct{ left, right string }
	var lines []line
	for _, spec := range flagSpecs {
		f := c.flags.Lookup(spec.name)
		var fields []any
		switch spec.name {
		case "socket":
			fields = []any{"value", strconv.Quote(f.DefValue)}
		case "backup-interval", "maintenance-bytes-per-second":
			fields = []any{"value", f.DefValue}
		}
		lines = append(lines, line{"      --" + spec.name + " " + text(lang, "daemon.usage.type."+spec.kind), text(lang, spec.key, fields...)})
	}
	lines = append(lines, line{"  -h, --help", text(lang, "daemon.flag.help")})
	width := 0
	for _, l := range lines {
		width = max(width, i18n.DisplayWidth(l.left))
	}
	for _, l := range lines {
		fmt.Fprintln(w, l.left+strings.Repeat(" ", width-i18n.DisplayWidth(l.left)+2)+l.right)
	}
}
