package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

// showConfig deliberately never opens the token file or contacts the server.
// Report only pairing metadata, even if new fields are added to config.Remote.
func (c *cli) showConfig() *cobra.Command {
	return &cobra.Command{
		Use:   "show",
		Short: "config.show",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			name, r, err := c.profile(cmd)
			if err != nil {
				return err
			}
			data := map[string]any{"remote": name, "url": r.URL, "auth": "device_token"}
			if r.Account != "" {
				data["account"] = r.Account
			}
			if r.Scopes != "" {
				data["scopes"] = strings.Split(r.Scopes, ",")
			}
			if r.ExpiresAt != "" {
				data["expires_at"] = r.ExpiresAt
			}
			field := func(value string) string {
				if value == "" {
					return c.text("label.unset")
				}
				return value
			}
			return c.result(data, fmt.Sprintf("%s: %s\n%s: %s\n%s: %s\n%s: %s\n%s: %s",
				c.text("label.remote"), name, c.text("label.server"), r.URL,
				c.text("label.account"), field(r.Account), c.text("label.scopes"), field(r.Scopes),
				c.text("label.expires"), field(r.ExpiresAt)))
		},
	}
}
