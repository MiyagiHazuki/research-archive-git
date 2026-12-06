package admin

import (
	"rag.local/nas/internal/i18n"
)

// errorPrefix completes the catalog key of every failure this package and
// its transport report: a Key names its message under it.
const errorPrefix = "admin.error."

// Param is one named value a message shows: a protocol field name or a
// bound fixed by this package, in the form safeParam accepts. Request
// content, paths and credentials never become one.
type Param struct {
	Name  string
	Value string
}

// Error is a failure of an admin operation that is reported to the caller.
// Code is the protocol's stable classification. Key completes errorPrefix to
// the catalog message the transport renders in the reader's language, with
// Params as its named values. Message is kept only so older callers compile;
// it is never shown, so no text reaches a caller except through the catalog.
// The transport never shows the text of any other error either.
type Error struct {
	Code    string
	Message string
	Key     string
	Params  []Param
}

func (e *Error) Error() string { return e.Code + ": " + e.Text("en") }

// Text is the human message in lang: the catalog message of a keyed
// failure, else the catalog's generic message. A parameter the message may
// not show yields the generic message as well, which keeps the code and never
// a value outside the allowlist.
func (e *Error) Text(lang string) string {
	if e.Key == "" {
		return i18n.Text(lang, "common.unknown")
	}
	args := make([]any, 0, 2*len(e.Params))
	for _, p := range e.Params {
		if !safeParam(p.Value) {
			return i18n.Text(lang, "common.unknown")
		}
		args = append(args, p.Name, p.Value)
	}
	return i18n.Text(lang, errorPrefix+e.Key, args...)
}

// safeParam accepts a protocol identifier or a number, the only values a
// message interpolates.
func safeParam(v string) bool {
	if v == "" || len(v) > 32 {
		return false
	}
	for i := 0; i < len(v); i++ {
		if c := v[i]; c != '_' && (c < '0' || c > '9') && (c < 'a' || c > 'z') {
			return false
		}
	}
	return true
}

// DetailError is a failure with the backend's structured facts behind it, such
// as the occupancy that blocks a quota reduction. It unwraps to the plain
// Error, so code-based classification sees the code.
type DetailError struct {
	Cause   *Error
	Details map[string]any
}

func (e *DetailError) Error() string { return e.Cause.Error() }

func (e *DetailError) Text(lang string) string { return e.Cause.Text(lang) }

func (e *DetailError) Unwrap() error { return e.Cause }

// DiagnosticFailed is doctor's refusal when checks failed: the report is
// the Details. The daemon words the report's own text for the request.
func DiagnosticFailed(report map[string]any) error {
	return &DetailError{Cause: &Error{Code: CodeDiagnosticFailed, Key: "diagnostic_failed"}, Details: report}
}
