package cli

import (
	"context"
	"errors"

	"github.com/spf13/cobra"
	"rag.local/client/internal/protocol"
	"rag.local/client/internal/transfer"
	"rag.local/nas/pkg/objectfmt"
)

var errCommitID = errors.New("invalid_commit_id")

func (c *cli) addDownloads(root *cobra.Command) {
	root.AddCommand(&cobra.Command{Use: "pull DIR", Short: "pull", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		return c.workspace(cmd, args[0], func(ctx context.Context, co *transfer.Coordinator) (transfer.Result, error) { return co.Pull(ctx) })
	}})
	root.AddCommand(&cobra.Command{Use: "clone ID DIR", Short: "clone", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		if !protocol.ValidRepoID(args[0]) {
			return errRepoID
		}
		return c.workspace(cmd, args[1], func(ctx context.Context, co *transfer.Coordinator) (transfer.Result, error) {
			return co.Clone(ctx, args[0])
		})
	}})
	root.AddCommand(&cobra.Command{Use: "export ID COMMIT DIR", Short: "export", Args: cobra.ExactArgs(3), RunE: func(cmd *cobra.Command, args []string) error {
		if !protocol.ValidRepoID(args[0]) {
			return errRepoID
		}
		id, err := objectfmt.ParseID(args[1])
		if err != nil {
			return errCommitID
		}
		return c.workspace(cmd, args[2], func(ctx context.Context, co *transfer.Coordinator) (transfer.Result, error) {
			return co.Export(ctx, args[0], id)
		})
	}})
}
