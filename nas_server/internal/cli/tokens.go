package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"rag.local/nas/pkg/adminapi"
)

// Bounds on token response bodies; anything larger is a malformed response.
const (
	maxTokenResponse  = 64 << 10
	maxTokensResponse = 16 << 20
)

// tokensPath addresses one token directly; a user's tokens hang off its
// /users entry.
const tokensPath = "/tokens"

// tokenScopes is the exact --scope allowlist; nothing else is sent.
var tokenScopes = map[string]bool{"repo:read": true, "repo:write": true, "profile:language": true}

// tokenCommand builds `ragctl token`: issue, list and revoke. A bare or
// misspelt call fails in RunE rather than through cobra.NoArgs, whose message
// repeats the argument: no token command may echo one, since a pasted secret
// is a plausible mistake.
func (c *cli) tokenCommand() *cobra.Command {
	token := &cobra.Command{
		Use: "token", Short: c.t("cli.token.short"), Args: cobra.ArbitraryArgs,
		RunE: func(*cobra.Command, []string) error {
			return &failure{exitArgument, "invalid_argument", c.t("cli.token.subcommand_required")}
		},
	}
	token.AddCommand(c.tokenIssueCommand(), c.tokenListCommand(), c.tokenRevokeCommand())
	return token
}

func (c *cli) tokenIssueCommand() *cobra.Command {
	var scope, expires string
	cmd := &cobra.Command{
		Use: "issue <username> --scope <scopes> [--expires <duration>]", Short: c.t("cli.token.issue.short"),
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if !adminapi.ValidUsername(name) {
				return c.invalidTokenUsername()
			}
			scopes, err := c.parseScopes(scope)
			if err != nil {
				return err
			}
			req := adminapi.IssueTokenRequest{Scopes: scopes}
			if cmd.Flags().Changed("expires") {
				ttl, err := c.parseExpires(expires)
				if err != nil {
					return err
				}
				ttlText := ttl.String()
				req.Expires = &ttlText
			}
			if err := c.checkSocket(); err != nil {
				return err
			}
			env, err := c.issueToken(cmd.Context(), name, req)
			if err != nil {
				return err
			}
			return c.printIssued(env, name)
		},
	}
	cmd.Flags().StringVar(&scope, "scope", "", c.t("cli.token.issue.flag.scope"))
	cmd.Flags().StringVar(&expires, "expires", "", c.t("cli.token.issue.flag.expires"))
	return cmd
}

func (c *cli) tokenListCommand() *cobra.Command {
	return &cobra.Command{
		Use: "list <username>", Short: c.t("cli.token.list.short"), Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !adminapi.ValidUsername(args[0]) {
				return c.invalidTokenUsername()
			}
			if err := c.checkSocket(); err != nil {
				return err
			}
			tokens, err := c.listTokens(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if c.asJSON {
				return c.writeJSON(adminapi.Envelope[[]adminapi.TokenInfo]{OK: true, Data: &tokens})
			}
			if len(tokens) == 0 {
				return c.printLine(c.t("cli.token.list.empty"))
			}
			for _, t := range tokens {
				if err := c.printLine(c.t("cli.token.list.line", c.tokenArgs(t)...)); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func (c *cli) tokenRevokeCommand() *cobra.Command {
	return &cobra.Command{
		Use: "revoke <token_id>", Short: c.t("cli.token.revoke.short"), Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !adminapi.ValidTokenID(args[0]) {
				return c.invalidTokenID()
			}
			if err := c.checkSocket(); err != nil {
				return err
			}
			env, err := c.revokeToken(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return c.printToken(env, "cli.token.revoked_line")
		},
	}
}

// issueToken posts the typed request and returns the 201 envelope. On any
// failure it returns a zero envelope: a partially decoded body may hold the
// secret, which must not survive an error.
func (c *cli) issueToken(ctx context.Context, name string, req adminapi.IssueTokenRequest) (adminapi.Envelope[adminapi.IssuedToken], error) {
	var zero adminapi.Envelope[adminapi.IssuedToken]
	body, err := json.Marshal(req)
	if err != nil {
		return zero, &failure{exitRuntime, "request_error", c.t("cli.net.request")}
	}
	env, err := adminRequest[adminapi.IssuedToken](ctx, c, http.MethodPost, userTokensPath(name), body, maxTokenResponse)
	if err != nil {
		return zero, err
	}
	if env.Data == nil || !adminapi.ValidTokenID(env.Data.ID) || env.Data.Token == "" {
		return zero, &failure{exitRuntime, "invalid_response", c.t("cli.token.invalid_response")}
	}
	return env, nil
}

func (c *cli) listTokens(ctx context.Context, name string) ([]adminapi.TokenInfo, error) {
	env, err := adminRequest[[]adminapi.TokenInfo](ctx, c, http.MethodGet, userTokensPath(name), nil, maxTokensResponse)
	if err != nil {
		return nil, err
	}
	if env.Data == nil {
		return []adminapi.TokenInfo{}, nil // Go encodes a nil slice as null
	}
	return *env.Data, nil
}

// revokeToken deletes one token and rejects an envelope that describes another.
func (c *cli) revokeToken(ctx context.Context, id string) (adminapi.Envelope[adminapi.TokenInfo], error) {
	env, err := adminRequest[adminapi.TokenInfo](ctx, c, http.MethodDelete, tokensPath+"/"+id, nil, maxTokenResponse)
	if err != nil {
		return env, err
	}
	if env.Data == nil || env.Data.ID != id {
		return env, &failure{exitRuntime, "invalid_response", c.t("cli.token.invalid_response")}
	}
	return env, nil
}

// userTokensPath is the token collection of one user.
func userTokensPath(name string) string {
	return adminapi.UsersPath + "/" + url.PathEscape(name) + tokensPath
}

// printIssued emits the issue envelope: as received under --json, or as one
// readable line followed by the secret, which appears this once only. The
// secret is appended in code rather than passed as a template argument, so
// it never reaches the message renderer.
func (c *cli) printIssued(env adminapi.Envelope[adminapi.IssuedToken], name string) error {
	if c.asJSON {
		return c.writeJSON(env)
	}
	t := env.Data.TokenInfo
	if err := c.printLine(c.t("cli.token.issued_line", append(c.tokenArgs(t), "username", name)...)); err != nil {
		return err
	}
	return c.printLine(c.t("cli.token.secret_prefix") + env.Data.Token)
}

// printToken emits a public token envelope such as the revoke reply: as
// received under --json, or as one line of the given template.
func (c *cli) printToken(env adminapi.Envelope[adminapi.TokenInfo], line string) error {
	if c.asJSON {
		return c.writeJSON(env)
	}
	return c.printLine(c.t(line, c.tokenArgs(*env.Data)...))
}

// tokenArgs supplies the facts of one token to its complete sentence: its
// id, the scopes joined by the list separator, the expiry as an unambiguous
// UTC timestamp and the status.
func (c *cli) tokenArgs(t adminapi.TokenInfo) []any {
	return []any{"id", t.ID, "scopes", strings.Join(t.Scopes, c.t("cli.token.scopes_separator")),
		"expires", t.ExpiresAt.UTC().Format(time.RFC3339), "status", t.Status}
}

func (c *cli) invalidTokenUsername() error {
	return &failure{exitArgument, "invalid_username", c.t("cli.token.invalid_username")}
}

// invalidTokenID also tells the operator that revoke takes the public id,
// not the secret.
func (c *cli) invalidTokenID() error {
	return &failure{exitArgument, "invalid_token_id", c.t("cli.token.invalid_id")}
}

// parseScopes splits --scope on commas and accepts each allowlisted value at
// most once. Rejections never repeat the value.
func (c *cli) parseScopes(s string) ([]string, error) {
	if s == "" {
		return nil, &failure{exitArgument, "invalid_scope", c.t("cli.token.scope_required")}
	}
	var scopes []string
	for _, scope := range strings.Split(s, ",") {
		if !tokenScopes[scope] || slices.Contains(scopes, scope) {
			return nil, &failure{exitArgument, "invalid_scope", c.t("cli.token.scope_invalid")}
		}
		scopes = append(scopes, scope)
	}
	return scopes, nil
}

// parseExpires reads --expires as a positive Go duration the same way the
// daemon does. Empty, unparsable and non-positive values are rejected without
// being repeated.
func (c *cli) parseExpires(s string) (time.Duration, error) {
	ttl, err := time.ParseDuration(s)
	if err != nil || ttl <= 0 {
		return 0, &failure{exitArgument, "invalid_expires", c.t("cli.token.expires_invalid")}
	}
	return ttl, nil
}
