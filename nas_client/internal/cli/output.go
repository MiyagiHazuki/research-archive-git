package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"unicode"

	"rag.local/client/internal/config"
	"rag.local/client/internal/protocol"
	"rag.local/client/internal/remote"
)

const (
	exitRuntime     = 1
	exitArgument    = 2
	exitPermission  = 3
	exitConflict    = 4
	exitUnavailable = 5
)

// envelope is the CLI contract. The HTTPS API itself has no envelope.
type envelope struct {
	OK    bool        `json:"ok"`
	Data  any         `json:"data"`
	Error *diagnostic `json:"error"`
}

type diagnostic struct {
	Code       string         `json:"code"`
	Message    string         `json:"message"`
	Status     int            `json:"http_status,omitempty"`
	Retryable  bool           `json:"retryable"`
	Details    map[string]any `json:"details"`
	RetryAfter string         `json:"retry_after,omitempty"`
}

var bearer = regexp.MustCompile("rag1~[A-Za-z0-9_-]{43}")

func (c *cli) writeJSON(reply envelope) error {
	body, err := json.Marshal(reply)
	if err != nil {
		return errOutput
	}
	// Redact the finished document, including string values in error details.
	body = bearer.ReplaceAllLiteral(body, []byte("[redacted]"))
	if _, err := c.out.Write(append(body, '\n')); err != nil {
		return errOutput
	}
	return nil
}

func (c *cli) result(data any, text string) error {
	if c.json {
		return c.writeJSON(envelope{OK: true, Data: data})
	}
	if _, err := fmt.Fprintln(c.out, bearer.ReplaceAllLiteralString(text, "[redacted]")); err != nil {
		return errOutput
	}
	return nil
}

func (c *cli) fail(stderr io.Writer, err error) int {
	exit, d := c.classify(err)
	if c.json {
		if c.writeJSON(envelope{Error: &d}) != nil {
			return exitRuntime
		}
	} else {
		fmt.Fprintln(stderr, bearer.ReplaceAllLiteralString(d.Message, "[redacted]"))
	}
	return exit
}

func (c *cli) classify(err error) (int, diagnostic) {
	var api *protocol.APIError
	if errors.As(err, &api) {
		return httpExit(api.Status, api.Code), diagnostic{
			Status: api.Status, Code: api.Code, Retryable: api.Retryable,
			Message: strings.Map(func(r rune) rune {
				if unicode.IsControl(r) {
					return ' '
				}
				return r
			}, api.Message),
			Details: publicDetails(api.Details), RetryAfter: api.RetryAfter,
		}
	}
	for _, e := range []struct {
		cause     error
		exit      int
		code, key string
	}{
		{errRepoID, exitArgument, "invalid_repository_id", "error.id"},
		{errName, exitArgument, "invalid_repository_name", "error.name"},
		{errPage, exitArgument, "invalid_page", "error.page"},
		{errConfirm, exitArgument, "confirmation_required", "error.confirm"},
		{errLanguage, exitArgument, "unsupported_language", "error.language"},
		{config.ErrConfig, exitArgument, "invalid_config", "error.config"},
		{config.ErrRemote, exitArgument, "invalid_remote", "error.remote"},
		{config.ErrToken, exitPermission, "invalid_token_file", "error.token"},
		{config.ErrCA, exitArgument, "invalid_ca", "error.ca"},
		{context.Canceled, exitRuntime, "canceled", "error.canceled"},
		{context.DeadlineExceeded, exitUnavailable, "timeout", "error.unavailable"},
		{remote.ErrUnavailable, exitUnavailable, "unavailable", "error.unavailable"},
		{remote.ErrIncompatible, exitRuntime, "incompatible", "error.incompatible"},
		{remote.ErrProtocol, exitRuntime, "invalid_response", "error.protocol"},
		{errOutput, exitRuntime, "output_error", "error.output"},
	} {
		if errors.Is(err, e.cause) {
			return e.exit, diagnostic{Code: e.code, Message: c.text(e.key)}
		}
	}
	// Never echo raw Cobra diagnostics: they can include an arbitrary argument.
	return exitArgument, diagnostic{Code: "invalid_argument", Message: c.text("error.arguments")}
}

func httpExit(status int, code string) int {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return exitPermission
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		return exitArgument
	case http.StatusInsufficientStorage:
		return exitConflict
	case http.StatusConflict:
		if code != "busy" {
			return exitConflict
		}
		return exitUnavailable
	case http.StatusRequestTimeout, http.StatusTooManyRequests:
		return exitUnavailable
	}
	if status >= 500 {
		return exitUnavailable
	}
	return exitRuntime
}

func publicDetails(raw json.RawMessage) map[string]any {
	var fields map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&fields); err != nil {
		return nil
	}
	for key := range fields {
		switch key {
		case "field", "reason", "min", "max", "limit", "limit_bytes", "required_scopes", "head", "shortage_bytes", "shortage_objects", "requested_bytes":
		default:
			delete(fields, key)
		}
	}
	return fields
}
