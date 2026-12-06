package admin

import (
	"context"
	"errors"

	"rag.local/nas/internal/auth"
	"rag.local/nas/pkg/adminapi"
)

const CodeTokenNotFound = "token_not_found"

func (s *Service) tokenInfo(g auth.Grant) adminapi.TokenInfo {
	return adminapi.TokenInfo{ID: g.ID, Scopes: g.Scopes(), ExpiresAt: g.ExpiresAt, Status: s.tokens.Status(g)}
}

// Only a validated public identifier, never bearer material, enters the audit trail.
func (s *Service) tokenResult(ctx context.Context, c Caller, action, target string, err error) error {
	var result error
	switch {
	case errors.Is(err, auth.ErrTokenSettings):
		result = &Error{Code: CodeInvalidArgument, Key: "invalid.token_request"}
	case errors.Is(err, auth.ErrTokenNotFound):
		result = &Error{Code: CodeTokenNotFound, Key: "token_not_found"}
	case errors.Is(err, auth.ErrUserNotFound):
		result = &Error{Code: CodeUserNotFound, Key: "user_not_found"}
	default:
		result = err
	}
	s.auditUserResult(ctx, c, action, target, result)
	return result
}

func (s *Service) IssueToken(ctx context.Context, c Caller, name string, req adminapi.IssueTokenRequest) (adminapi.IssuedToken, error) {
	const action = "token.issue"
	if err := s.authorize(ctx, c, action); err != nil {
		return adminapi.IssuedToken{}, err
	}
	g, key, err := s.tokens.Issue(ctx, name, req.Scopes, req.Expires)
	if err != nil {
		return adminapi.IssuedToken{}, s.tokenResult(ctx, c, action, name, err)
	}
	s.tokenResult(ctx, c, action, g.ID, nil)
	return adminapi.IssuedToken{TokenInfo: s.tokenInfo(g), Token: key}, nil
}

func (s *Service) ListTokens(ctx context.Context, c Caller, name string) ([]adminapi.TokenInfo, error) {
	const action = "token.list"
	if err := s.authorize(ctx, c, action); err != nil {
		return nil, err
	}
	grants, err := s.tokens.List(ctx, name)
	if err = s.tokenResult(ctx, c, action, name, err); err != nil {
		return nil, err
	}
	list := make([]adminapi.TokenInfo, len(grants))
	for i, g := range grants {
		list[i] = s.tokenInfo(g)
	}
	return list, nil
}

func (s *Service) RevokeToken(ctx context.Context, c Caller, id string) (adminapi.TokenInfo, error) {
	const action = "token.revoke"
	if err := s.authorize(ctx, c, action); err != nil {
		return adminapi.TokenInfo{}, err
	}
	if !adminapi.ValidTokenID(id) {
		return adminapi.TokenInfo{}, s.tokenResult(ctx, c, action, "(invalid)", auth.ErrTokenSettings)
	}
	g, err := s.tokens.Revoke(ctx, id)
	if err = s.tokenResult(ctx, c, action, id, err); err != nil {
		return adminapi.TokenInfo{}, err
	}
	return s.tokenInfo(g), nil
}
