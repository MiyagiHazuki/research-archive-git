package cli

import (
	"context"

	"github.com/spf13/cobra"
	"rag.local/client/internal/i18n"
	"rag.local/client/internal/protocol"
	"rag.local/client/internal/remote"
)

// An account preference needs only profile:language. In particular it must
// not depend on a preliminary capabilities call (which needs a repo scope).
func (c *cli) language() *cobra.Command {
	group := c.group("language", "language")
	run := func(cmd *cobra.Command, args []string) error {
		var value *string
		if cmd.Name() == "set" {
			tag, ok := i18n.Canonical(args[0])
			if !ok {
				return errLanguage
			}
			value = &tag
		}
		return c.request(cmd, func(ctx context.Context, client *remote.Client) error {
			var lang protocol.Language
			var err error
			if cmd.Name() == "get" {
				lang, err = client.Language(ctx)
			} else {
				lang, err = client.SetLanguage(ctx, value)
			}
			if err != nil {
				return err
			}
			label := c.text("label.unset")
			if lang.Language != nil {
				label = *lang.Language
			}
			return c.result(lang, c.text("label.language")+": "+label)
		})
	}
	group.AddCommand(
		&cobra.Command{Use: "get", Short: "language.get", Args: cobra.NoArgs, RunE: run},
		&cobra.Command{Use: "set TAG", Short: "language.set", Args: cobra.ExactArgs(1), RunE: run},
		&cobra.Command{Use: "reset", Short: "language.reset", Args: cobra.NoArgs, RunE: run},
	)
	return group
}
