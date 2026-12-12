package cli

import (
	"strings"

	"github.com/spf13/cobra"
	"rag.local/client/skills"
)

// skill is usable before setup, including when repairing a broken configuration.
func (c *cli) skill() *cobra.Command {
	return &cobra.Command{
		Use:   "skill [server|client]",
		Short: "skill",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if err := c.prepare(true); err != nil {
				return err
			}
			path, body := "SKILL.md", skills.Guide
			if len(args) == 1 {
				switch args[0] {
				case "server":
					path, body = "references/server.md", skills.Server
				case "client":
					path, body = "references/client.md", skills.Client
				default:
					return errArguments
				}
			}
			// result appends a line feed in text mode. Preserve the source bytes in both formats.
			return c.result(map[string]string{"path": path, "markdown": body}, strings.TrimSuffix(body, "\n"))
		},
	}
}
