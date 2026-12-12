package cli

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"rag.local/client/internal/protocol"
	"rag.local/client/internal/remote"
	"rag.local/client/internal/transfer"
	"rag.local/nas/pkg/objectfmt"
)

var (
	errHistoryConfirm = errors.New("confirm history operation")
	errHistoryLimit   = errors.New("invalid history limit")
)

func (c *cli) addHistory(root *cobra.Command) {
	var pruneConfirmed, restoreConfirmed bool
	prune := &cobra.Command{Use: "prune ID COMMIT", Short: "prune", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		if !pruneConfirmed {
			return errHistoryConfirm
		}
		if !protocol.ValidRepoID(args[0]) {
			return errRepoID
		}
		id, err := objectfmt.ParseID(args[1])
		if err != nil {
			return errCommitID
		}
		return c.request(cmd, func(ctx context.Context, client *remote.Client) error {
			if err := requireTransfers(ctx, client); err != nil {
				return err
			}
			record, err := client.Prune(ctx, args[0], id)
			if err != nil {
				return err
			}
			return c.result(record, c.text("label.pruned")+": "+id.String())
		})
	}}
	prune.Flags().BoolVar(&pruneConfirmed, "confirm", false, "flag.history_confirm")
	restore := &cobra.Command{Use: "restore COMMIT [DIR]", Short: "restore", Args: cobra.RangeArgs(1, 2), RunE: func(cmd *cobra.Command, args []string) error {
		if !restoreConfirmed {
			return errHistoryConfirm
		}
		source, err := objectfmt.ParseID(args[0])
		if err != nil {
			return errCommitID
		}
		return c.workspace(cmd, directory(args[1:]), func(ctx context.Context, co *transfer.Coordinator) (transfer.Result, error) {
			return co.Restore(ctx, source)
		})
	}}
	restore.Flags().BoolVar(&restoreConfirmed, "confirm", false, "flag.history_confirm")
	root.AddCommand(c.logCommand(), prune, restore)
}

func requireTransfers(ctx context.Context, client *remote.Client) error {
	caps, err := client.Capabilities(ctx)
	if err != nil {
		return err
	}
	if !caps.TransfersEnabled {
		return transfer.ErrDisabled
	}
	return nil
}

func (c *cli) logCommand() *cobra.Command {
	var limit int
	var cursor string
	cmd := &cobra.Command{Use: "log ID", Short: "log", Args: repoID, RunE: func(cmd *cobra.Command, args []string) error {
		if limit < 1 || limit > protocol.MaxListLimit {
			return errHistoryLimit
		}
		if cmd.Flags().Changed("cursor") {
			if _, err := objectfmt.ParseID(cursor); err != nil {
				return errCommitID
			}
		}
		return c.request(cmd, func(ctx context.Context, client *remote.Client) error {
			if err := requireTransfers(ctx, client); err != nil {
				return err
			}
			page, err := client.History(ctx, args[0], cursor, limit)
			if err != nil {
				return err
			}
			lines := make([]string, 0, len(page.Commits)+1)
			if len(page.Commits) == 0 {
				lines = append(lines, c.text("label.history_empty"))
			}
			for _, r := range page.Commits {
				date := time.Unix(0, r.TimeNS).UTC().Format(time.RFC3339)
				line := fmt.Sprintf("%s  %s  %s  %s", r.ID, date, r.Author, strconv.Quote(r.Message))
				if !r.Retained {
					line += "  [" + c.text("label.pruned") + "]"
				}
				lines = append(lines, line)
			}
			if page.NextCursor != nil {
				lines = append(lines, c.text("label.next")+": --cursor "+page.NextCursor.String())
			}
			return c.result(page, strings.Join(lines, "\n"))
		})
	}}
	cmd.Flags().IntVar(&limit, "limit", protocol.DefaultListLimit, "flag.limit")
	cmd.Flags().StringVar(&cursor, "cursor", "", "flag.history_cursor")
	return cmd
}
