package admin

import (
	"context"
	"errors"
	"slices"

	"rag.local/nas/internal/auth"
	"rag.local/nas/internal/repository"
	"rag.local/nas/internal/transaction"
	"rag.local/nas/pkg/adminapi"
)

// Operations is the backend of the management operations behind
// /operations/{action}; transfer implements it and cmd/ragd wires it in.
// Operate receives an action from the fixed allowlist below and a request
// already validated against that action. The result is JSON-encodable and its
// shape depends on the action: adminapi.Impact for the destructive ones, also
// when DryRun previews the change.
type Operations interface {
	Operate(ctx context.Context, action string, req adminapi.OperationRequest) (any, error)
}

// Protocol error codes of operation results.
const (
	CodeNotFound           = "not_found"
	CodeConflict           = "conflict"
	CodeBusy               = "busy"
	CodeUnknownAction      = "unknown_action"
	CodeQuotaInUse         = "quota_in_use"
	CodeServiceUnavailable = "service_unavailable"
)

// SessionStates are the session states a transaction listing may filter by.
var SessionStates = []string{"CREATED", "RESERVED", "UPLOADING", "VERIFYING", "COMMITTED", "ABORTED", "EXPIRED", "FAILED"}

// fieldRule says whether an action's request carries a field.
type fieldRule uint8

const (
	forbidden fieldRule = iota
	optional
	required
)

// operation is one allowlist entry: the fields that name its target, the ones
// it accepts, and whether it changes durable state and so needs dry_run or
// confirm. The key is also the audit label and the only action string that
// reaches the backend.
type operation struct {
	kind        string // target kind for the audit trail and messages
	user        fieldRule
	repo        fieldRule // repository name, always together with a user
	session     fieldRule
	state       fieldRule
	limit       fieldRule // limit_bytes
	maxObjects  fieldRule // max_objects
	destructive bool      // exactly one of dry_run or confirm
}

var operations = map[string]operation{
	"user.disable":  {kind: "user", user: required, destructive: true},
	"user.enable":   {kind: "user", user: required},
	"user.delete":   {kind: "user", user: required, destructive: true},
	"quota.set":     {kind: "user", user: required, limit: required, maxObjects: optional},
	"quota.show":    {kind: "user", user: optional},
	"storage.stats": {},
	"repo.list":     {kind: "repository", user: optional},
	"repo.inspect":  {kind: "repository", user: required, repo: required},
	"repo.delete":   {kind: "repository", user: required, repo: required, destructive: true},
	"tx.list":       {kind: "session", state: optional},
	"tx.inspect":    {kind: "session", session: required},
	"tx.abort":      {kind: "session", session: required, destructive: true},
}

// Operate performs one management operation for a local caller. The action
// selects a fixed allowlist entry and the request is validated against it
// before the backend runs; only a validated target reaches the audit trail.
func (s *Service) Operate(ctx context.Context, c Caller, action string, req adminapi.OperationRequest) (any, error) {
	spec, known := operations[action]
	label := action
	if !known {
		label = "operation" // an arbitrary action string never reaches the log
	}
	if err := s.authorize(ctx, c, label); err != nil {
		return nil, err
	}
	if !known {
		return nil, &Error{Code: CodeUnknownAction, Key: "unknown_operation"}
	}
	target, err := spec.validate(req)
	if err != nil {
		s.auditOperation(ctx, c, action, "(invalid)", err)
		return nil, err
	}
	if s.ops == nil {
		err = &Error{Code: CodeServiceUnavailable, Key: "operations_unavailable"}
	} else {
		var result any
		if result, err = s.ops.Operate(ctx, action, req); err == nil {
			s.auditOperation(ctx, c, action, target, nil)
			return result, nil
		}
		err = backendFailure(operations[action].kind, err)
	}
	s.auditOperation(ctx, c, action, target, err)
	return nil, err
}

// invalid classifies a rejected value. The value itself is never part of it.
func invalid(key string) error { return &Error{Code: CodeInvalidArgument, Key: "invalid." + key} }

// validate checks the field values first, so a malformed value is never part
// of an error or the audit trail, then their presence for this action. It
// returns the audit target.
func (o operation) validate(r adminapi.OperationRequest) (string, error) {
	var err error
	switch {
	case r.User != "" && !adminapi.ValidUsername(r.User):
		err = invalid("user")
	case r.Repo != "" && !repository.ValidName(r.Repo):
		err = invalid("repository")
	case r.Session != "" && !repository.ValidID(r.Session):
		err = invalid("session")
	case r.State != "" && !slices.Contains(SessionStates, r.State):
		err = invalid("session_state")
	case r.LimitBytes != nil && *r.LimitBytes <= 0, r.MaxObjects != nil && *r.MaxObjects <= 0:
		err = &Error{Code: CodeInvalidArgument, Key: "limits_positive"}
	case o.destructive && r.DryRun == r.Confirm:
		err = confirmationRequired()
	case !o.destructive && (r.DryRun || r.Confirm):
		err = confirmationUnexpected()
	}
	err = presence(err,
		presenceRule{o.user, "user", r.User != ""},
		presenceRule{o.repo, "repo", r.Repo != ""},
		presenceRule{o.session, "session", r.Session != ""},
		presenceRule{o.state, "state", r.State != ""},
		presenceRule{o.limit, "limit_bytes", r.LimitBytes != nil},
		presenceRule{o.maxObjects, "max_objects", r.MaxObjects != nil},
	)
	if err != nil {
		return "", err
	}
	switch {
	case o.repo == required:
		return r.User + "/" + r.Repo, nil
	case o.user == required:
		return r.User, nil
	case o.session == required:
		return r.Session, nil
	case r.User != "":
		return r.User, nil // a listing filtered by user
	}
	return "*", nil
}

// presenceRule is one field of an allowlist entry for the presence check.
type presenceRule struct {
	rule fieldRule
	name string
	set  bool
}

// presence reports the first presence error among the fields once their
// values passed validation (err is nil): a required field that is unset, or a
// set field the action rejects. err is returned unchanged otherwise.
func presence(err error, fields ...presenceRule) error {
	if err != nil {
		return err
	}
	for _, f := range fields {
		switch {
		case f.rule == required && !f.set:
			return fieldRefused("field_required", f.name)
		case f.rule == forbidden && f.set:
			return fieldRefused("field_unexpected", f.name)
		}
	}
	return nil
}

// fieldRefused names a protocol field in a presence message; the name is the
// JSON key, which every language shows as is.
func fieldRefused(key, field string) error {
	return &Error{Code: CodeInvalidArgument, Key: key, Params: []Param{{"field", field}}}
}

func confirmationRequired() error {
	return &Error{Code: CodeInvalidArgument, Key: "confirmation_required"}
}

func confirmationUnexpected() error {
	return &Error{Code: CodeInvalidArgument, Key: "confirmation_unexpected"}
}

// backendFailure maps a backend failure to a protocol error; kind names
// the target in the message. Details of a typed transaction.Error always
// survive; quota_in_use also keeps its code, since the operator needs to see
// why a reduction was refused. Every other failure is named by its sentinel
// class.
func backendFailure(kind string, err error) error {
	var ae *Error
	if errors.As(err, &ae) {
		return err
	}
	var te *transaction.Error
	typed := errors.As(err, &te)
	var code string
	switch {
	case typed && te.Code == CodeQuotaInUse:
		code = CodeQuotaInUse
	case errors.Is(err, auth.ErrUserNotFound):
		code = CodeUserNotFound
	case errors.Is(err, transaction.ErrNotFound), errors.Is(err, repository.ErrNotFound):
		code = CodeNotFound
	case errors.Is(err, transaction.ErrInvalid), errors.Is(err, repository.ErrInvalid), errors.Is(err, auth.ErrInvalid):
		code = CodeInvalidArgument
	case errors.Is(err, transaction.ErrBusy):
		code = CodeBusy
	case errors.Is(err, transaction.ErrConflict), errors.Is(err, transaction.ErrIncomplete), errors.Is(err, repository.ErrExists), typed:
		code = CodeConflict
	default:
		return err
	}
	e := failureError(code, kind)
	if !typed || len(te.Details) == 0 {
		return e
	}
	return &DetailError{Cause: e, Details: te.Details}
}

// failureKeys names the message of each backend failure class; a not-found
// failure is worded for its target kind instead. The text lives in the
// catalog; the kind only selects it.
var failureKeys = map[string]string{
	CodeQuotaInUse:      "quota_in_use",
	CodeBusy:            "busy",
	CodeConflict:        "conflict",
	CodeInvalidArgument: "request_rejected",
}

var notFoundKeys = map[string]string{
	"":                   "operation_target",
	"user":               "user",
	"repository":         "repository",
	"session":            "session",
	"job":                "job",
	"garbage collection": "garbage_collection",
	"verification":       "verification",
	"ledger":             "ledger",
	"diagnosis":          "diagnosis",
	"audit log":          "audit_log",
	"metadata backup":    "metadata_backup",
}

// failureError is the classified refusal of a backend failure.
func failureError(code, kind string) *Error {
	key, known := failureKeys[code]
	switch {
	case code == CodeNotFound:
		key = "not_found." + notFoundKeys[kind]
	case !known:
		key = "failed"
	}
	return &Error{Code: code, Key: key}
}

// auditOperation records the outcome of one operation. The target is the
// validated one from operation.validate, or a fixed marker.
func (s *Service) auditOperation(ctx context.Context, c Caller, action, target string, err error) {
	outcome := "success"
	if err != nil {
		outcome = "failed"
		var ae *Error
		if errors.As(err, &ae) {
			outcome = ae.Code
		}
	}
	s.recordOutcome(ctx, c, action, target, outcome)
	s.logger.InfoContext(ctx, "admin result", "action", action, "target", target, "uid", c.UID, "gid", c.GID, "outcome", outcome)
}
