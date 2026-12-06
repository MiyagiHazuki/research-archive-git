package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"rag.local/nas/pkg/adminapi"
)

const (
	ReadScope       = "repo:read"
	WriteScope      = "repo:write"
	LanguageScope   = "profile:language"
	DefaultTokenTTL = 30 * 24 * time.Hour
	bearerPrefix    = "rag1~"
)

var (
	ErrTokenSettings = errors.New("invalid token settings")
	ErrTokenNotFound = errors.New("token not found")
	ErrCredential    = errors.New("credential not accepted")
)

// Grant is non-secret metadata. Every permission must be requested explicitly.
// Language is the owner's stored preference, empty while unset; storage fills
// it only for a grant that passed its status tests, never for a listing or a
// revocation.
type Grant struct {
	ID, Username string
	Permissions  int
	ExpiresAt    time.Time
	Revoked      bool
	Language     string
}

// Repository access keeps bits 1 and 2; the profile permission is independent.
func scopeBit(scope string) int {
	switch scope {
	case ReadScope:
		return 1
	case WriteScope:
		return 2
	case LanguageScope:
		return 4
	}
	return 0
}

func (g Grant) Scopes() []string {
	var scopes []string
	for _, scope := range []string{ReadScope, WriteScope, LanguageScope} {
		if g.Permissions&scopeBit(scope) != 0 {
			scopes = append(scopes, scope)
		}
	}
	return scopes
}

func (g Grant) Status(now time.Time) string {
	if g.Revoked {
		return "revoked"
	}
	if !now.Before(g.ExpiresAt) {
		return "expired"
	}
	return "active"
}

type TokenStore interface {
	InsertToken(context.Context, Grant, [32]byte) error
	UserTokens(context.Context, string) ([]Grant, error)
	RevokeToken(context.Context, string) (Grant, error)
	FindToken(context.Context, [32]byte) (Grant, error)
	// AccountLanguage is called only after a grant passed its status tests.
	AccountLanguage(context.Context, Grant) (string, error)
}

type Tokens struct {
	store TokenStore
	now   func() time.Time
}

func NewTokens(store TokenStore, now func() time.Time) *Tokens {
	if now == nil {
		now = time.Now
	}
	return &Tokens{store: store, now: now}
}

// Status evaluates expiry using the same clock as issuance and verification.
func (t *Tokens) Status(g Grant) string { return g.Status(t.now()) }

// Issue returns the bearer only after the digest and grant have committed.
func (t *Tokens) Issue(ctx context.Context, name string, scopes []string, expires *string) (Grant, string, error) {
	if !adminapi.ValidUsername(name) || len(scopes) == 0 {
		return Grant{}, "", ErrTokenSettings
	}
	mask := 0
	for _, scope := range scopes {
		bit := scopeBit(scope)
		if bit == 0 || mask&bit != 0 {
			return Grant{}, "", ErrTokenSettings
		}
		mask |= bit
	}
	ttl := DefaultTokenTTL
	if expires != nil {
		var err error
		ttl, err = time.ParseDuration(*expires)
		if err != nil || ttl <= 0 {
			return Grant{}, "", ErrTokenSettings
		}
	}
	var id [16]byte
	var key [32]byte
	if _, err := rand.Read(id[:]); err != nil {
		return Grant{}, "", err
	}
	if _, err := rand.Read(key[:]); err != nil {
		return Grant{}, "", err
	}
	bearer := bearerPrefix + base64.RawURLEncoding.EncodeToString(key[:])
	g := Grant{ID: "t_" + hex.EncodeToString(id[:]), Username: name, Permissions: mask, ExpiresAt: t.now().UTC().Add(ttl)}
	if err := t.store.InsertToken(ctx, g, sha256.Sum256([]byte(bearer))); err != nil {
		return Grant{}, "", err
	}
	return g, bearer, nil
}

func (t *Tokens) List(ctx context.Context, name string) ([]Grant, error) {
	if !adminapi.ValidUsername(name) {
		return nil, ErrTokenSettings
	}
	return t.store.UserTokens(ctx, name)
}

func (t *Tokens) Revoke(ctx context.Context, id string) (Grant, error) {
	if !adminapi.ValidTokenID(id) {
		return Grant{}, ErrTokenSettings
	}
	return t.store.RevokeToken(ctx, id)
}

// Authenticate resolves the current grant. A fresh lookup reflects revocation and
// account disablement on the next request, independent of connection reuse.
func (t *Tokens) Authenticate(ctx context.Context, bearer string) (Grant, error) {
	if len(bearer) != len(bearerPrefix)+43 || !strings.HasPrefix(bearer, bearerPrefix) {
		return Grant{}, ErrCredential
	}
	g, err := t.store.FindToken(ctx, sha256.Sum256([]byte(bearer)))
	if errors.Is(err, ErrTokenNotFound) {
		return Grant{}, ErrCredential
	}
	if err != nil {
		return Grant{}, err
	}
	if t.Status(g) != "active" {
		return Grant{}, ErrCredential
	}
	// The preference is read only now, so a revoked or expired credential
	// never queries the account, and the row is checked again so a grant
	// revoked since the lookup reveals nothing.
	if g.Language, err = t.store.AccountLanguage(ctx, g); err != nil {
		return Grant{}, err
	}
	return g, nil
}

// Permits reports whether a stored scope mask grants exactly one permission.
func Permits(mask int, scope string) bool {
	bit := scopeBit(scope)
	return bit != 0 && mask&bit != 0
}

func (g Grant) Allows(scope string) bool { return Permits(g.Permissions, scope) }

// Verify resolves a bearer to its owner for exactly one requested operation.
func (t *Tokens) Verify(ctx context.Context, bearer, requiredScope string) (string, error) {
	g, err := t.Authenticate(ctx, bearer)
	if err != nil {
		return "", err
	}
	if !g.Allows(requiredScope) {
		return "", ErrCredential
	}
	return g.Username, nil
}
