package admin

import (
	"context"
	"errors"

	"rag.local/nas/internal/auth"
	"rag.local/nas/pkg/adminapi"
)

// UserStore persists accounts; storage implements it, while cmd/ragd wires it in.
type UserStore interface {
	CreateUser(context.Context, auth.User) error
	InspectUser(context.Context, string) (auth.User, error)
	ListUsers(context.Context) ([]auth.User, error)
}

const (
	CodeInvalidArgument = "invalid_argument"
	CodeUserExists      = "user_exists"
	CodeUserNotFound    = "user_not_found"
)

func accountError(err error) error {
	switch {
	case errors.Is(err, auth.ErrInvalid):
		return &Error{Code: CodeInvalidArgument, Key: "invalid.account"}
	case errors.Is(err, auth.ErrUserExists):
		return &Error{Code: CodeUserExists, Key: "user_exists"}
	case errors.Is(err, auth.ErrUserNotFound):
		return &Error{Code: CodeUserNotFound, Key: "user_not_found"}
	default:
		return err
	}
}

func userView(u auth.User) adminapi.User {
	return adminapi.User{Username: u.Name, QuotaBytes: u.QuotaBytes, MaxObjects: u.MaxObjects, Status: u.Status, RepositoryCount: u.Repositories}
}

func (s *Service) CreateUser(ctx context.Context, c Caller, input adminapi.CreateUserRequest) (adminapi.User, error) {
	if err := s.authorize(ctx, c, "user.create"); err != nil {
		return adminapi.User{}, err
	}
	u, err := auth.NewUser(input.Username, input.QuotaBytes, input.MaxObjects)
	if err == nil {
		err = s.users.CreateUser(ctx, u)
	}
	s.auditUserResult(ctx, c, "user.create", input.Username, err)
	if err != nil {
		return adminapi.User{}, accountError(err)
	}
	return userView(u), nil
}

func (s *Service) InspectUser(ctx context.Context, c Caller, name string) (adminapi.User, error) {
	if err := s.authorize(ctx, c, "user.inspect"); err != nil {
		return adminapi.User{}, err
	}
	if !adminapi.ValidUsername(name) {
		return adminapi.User{}, accountError(auth.ErrInvalid)
	}
	u, err := s.users.InspectUser(ctx, name)
	s.auditUserResult(ctx, c, "user.inspect", name, err)
	return userView(u), accountError(err)
}

func (s *Service) ListUsers(ctx context.Context, c Caller) ([]adminapi.User, error) {
	if err := s.authorize(ctx, c, "user.list"); err != nil {
		return nil, err
	}
	users, err := s.users.ListUsers(ctx)
	s.auditUserResult(ctx, c, "user.list", "*", err)
	if err != nil {
		return nil, err
	}
	result := make([]adminapi.User, len(users))
	for i, u := range users {
		result[i] = userView(u)
	}
	return result, nil
}

func (s *Service) auditUserResult(ctx context.Context, c Caller, action, target string, err error) {
	// Do not copy unvalidated request bodies or untrusted strings into the audit log.
	if target != "*" && !adminapi.ValidUsername(target) {
		target = "(invalid)"
	}
	outcome := "success"
	if err != nil {
		outcome = "failed"
		var ae *Error
		if errors.As(accountError(err), &ae) {
			outcome = ae.Code
		}
	}
	s.recordOutcome(ctx, c, action, target, outcome)
	s.logger.InfoContext(ctx, "admin result", "action", action, "target", target, "uid", c.UID, "gid", c.GID, "outcome", outcome)
}
