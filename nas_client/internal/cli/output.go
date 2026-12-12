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
	"rag.local/client/internal/snapshot"
	"rag.local/client/internal/state"
	"rag.local/client/internal/transfer"
	"rag.local/client/internal/worktree"
	"rag.local/nas/pkg/objectfmt"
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
		if d.Status == http.StatusInsufficientStorage {
			for _, key := range []string{"shortage_bytes", "shortage_objects"} {
				if n, ok := d.Details[key].(json.Number); ok && n.String() != "0" {
					fmt.Fprintf(stderr, "%s: %s\n", c.text("label."+key), n)
				}
			}
		}
		if d.Status == http.StatusConflict && d.Code == "head_conflict" {
			if head, ok := d.Details["head"].(string); ok {
				if _, err := objectfmt.ParseID(head); err == nil {
					fmt.Fprintln(stderr, "HEAD:", head)
				}
			}
		}
	}
	return exit
}

func (c *cli) classify(err error) (int, diagnostic) {
	var stale *transfer.HeadConflict
	if errors.As(err, &stale) {
		return exitConflict, diagnostic{Code: "head_conflict", Message: fmt.Sprintf("%s (base_head: %s, HEAD: %s)", c.text("error.head"), displayHead(stale.Base), displayHead(stale.Head)), Details: map[string]any{"base_head": stale.Base, "head": stale.Head}}
	}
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
		{errHistoryConfirm, exitArgument, "confirmation_required", "error.history_confirm"},
		{errHistoryLimit, exitArgument, "invalid_page", "error.history_limit"},
		{transfer.ErrRestorePending, exitConflict, "restore_pending", "error.restore_pending"},
		{errLanguage, exitArgument, "unsupported_language", "error.language"},
		{errTimeout, exitArgument, "invalid_timeout", "error.invalid_timeout"},
		{config.ErrConfig, exitArgument, "invalid_config", "error.config"},
		{config.ErrRemote, exitArgument, "invalid_remote", "error.remote"},
		{config.ErrToken, exitPermission, "invalid_token_file", "error.token"},
		{config.ErrCA, exitArgument, "invalid_ca", "error.ca"},
		{context.Canceled, exitRuntime, "canceled", "error.canceled"},
		{context.DeadlineExceeded, exitUnavailable, "timeout", "error.timeout"},
		{remote.ErrUnavailable, exitUnavailable, "unavailable", "error.unavailable"},
		{remote.ErrIncompatible, exitRuntime, "incompatible", "error.incompatible"},
		{remote.ErrProtocol, exitRuntime, "invalid_response", "error.protocol"},
		{errOutput, exitRuntime, "output_error", "error.output"},
		{transfer.ErrUnbound, exitConflict, "not_initialized", "error.unbound"},
		{transfer.ErrBound, exitConflict, "already_initialized", "error.bound"},
		{transfer.ErrOrigin, exitConflict, "origin_mismatch", "error.origin"},
		{transfer.ErrDirty, exitConflict, "local_changes", "error.dirty"},
		{transfer.ErrIdle, exitConflict, "no_transfer", "error.idle"},
		{transfer.ErrTerminal, exitConflict, "session_ended", "error.terminal"},
		{transfer.ErrDisabled, exitUnavailable, "transfers_disabled", "error.disabled"},
		{transfer.ErrPending, exitConflict, "pending_transfer", "state.PENDING"},
		{state.ErrLocked, exitConflict, "workspace_locked", "error.locked"},
		{state.ErrUnsafe, exitArgument, "unsafe_path", "error.unsafe"},
		{worktree.ErrUnsafe, exitArgument, "unsafe_path", "error.unsafe"},
		{worktree.ErrChanged, exitConflict, "source_changed", "error.changed"},
		{snapshot.ErrLimit, exitArgument, "snapshot_limit", "error.limit"},
		{snapshot.ErrInvalid, exitRuntime, "integrity_error", "error.integrity"},
		{worktree.ErrSpace, exitRuntime, "local_space", "error.space"},
		{worktree.ErrDestination, exitConflict, "destination_exists", "error.destination"},
		{state.ErrCorrupt, exitRuntime, "integrity_error", "error.integrity"},
		{errCommitID, exitArgument, "invalid_commit_id", "error.commit"},
		{transfer.ErrInvalid, exitRuntime, "integrity_error", "error.integrity"},
		{transfer.ErrLocal, exitRuntime, "workspace_error", "error.runtime"},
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
