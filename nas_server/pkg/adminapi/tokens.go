package adminapi

import (
	"regexp"
	"time"
)

var tokenIDPattern = regexp.MustCompile(`^t_[0-9a-f]{32}$`)

func ValidTokenID(id string) bool { return tokenIDPattern.MatchString(id) }

type IssueTokenRequest struct {
	Scopes  []string `json:"scopes"`
	Expires *string  `json:"expires,omitempty"`
}

// TokenInfo is safe to return after issuance. The secret belongs only to IssuedToken.
type TokenInfo struct {
	ID        string    `json:"id"`
	Scopes    []string  `json:"scopes"`
	ExpiresAt time.Time `json:"expires_at"`
	Status    string    `json:"status"`
}

type IssuedToken struct {
	TokenInfo
	Token string `json:"token"`
}
