package cli

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"rag.local/client/internal/config"
	"rag.local/client/internal/protocol"
	"rag.local/client/internal/remote"
	"rag.local/client/internal/transfer"
)

func (c *cli) addTransfers(root *cobra.Command) {
	var message string
	push := &cobra.Command{Use: "push [DIR]", Short: "push", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		return c.workspace(cmd, directory(args), func(ctx context.Context, co *transfer.Coordinator) (transfer.Result, error) {
			return co.Push(ctx, message)
		})
	}}
	push.Flags().StringVarP(&message, "message", "m", "", "flag.message")
	bind := &cobra.Command{Use: "init ID DIR", Short: "init", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		if !protocol.ValidRepoID(args[0]) {
			return errRepoID
		}
		return c.workspace(cmd, args[1], func(ctx context.Context, co *transfer.Coordinator) (transfer.Result, error) {
			return co.Init(ctx, args[0])
		})
	}}
	root.AddCommand(bind, push)
	c.addDownloads(root)
	for _, name := range []string{"status", "resume", "abort"} {
		root.AddCommand(&cobra.Command{Use: name + " [DIR]", Short: name, Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			return c.workspace(cmd, directory(args), func(ctx context.Context, co *transfer.Coordinator) (transfer.Result, error) {
				switch name {
				case "status":
					return co.Status(ctx)
				case "resume":
					return co.Resume(ctx)
				default:
					return co.Abort(ctx)
				}
			})
		}})
	}
}

func directory(args []string) string {
	if len(args) == 0 {
		return "."
	}
	return args[0]
}

func (c *cli) protectedFiles() []string {
	// Protect the entire private profile even when a different file is selected.
	paths := []string{c.settings.Path, config.HomeDir()}
	for _, server := range c.settings.Remotes {
		paths = append(paths, server.TokenFile, server.CAFile)
	}
	return paths
}

// workspace acquires one exclusive lock for an invocation. Status reads no
// token file and can run without network access or a working credential.
func (c *cli) workspace(cmd *cobra.Command, dir string, run func(context.Context, *transfer.Coordinator) (transfer.Result, error)) error {
	if dir == "" {
		return errArguments
	}
	var server transfer.Metadata
	var origin string
	if cmd.Name() == "status" {
		if err := c.prepare(false); err != nil {
			return err
		}
	} else {
		client, err := c.open(cmd)
		if err != nil {
			return err
		}
		defer client.Close()
		selected, err := c.settings.Select(c.name)
		if err != nil {
			return err
		}
		server, origin = client, selected.URL
	}
	ctx, cancel := c.operationContext(cmd.Context())
	defer cancel()
	co, err := transfer.Open(ctx, dir, origin, server, c.protectedFiles())
	if err != nil {
		return errors.Join(transfer.ErrLocal, err)
	}
	defer co.Close()
	result, err := run(ctx, co)
	if err != nil {
		if errors.Is(err, remote.ErrArgument) {
			return errArguments
		}
		return errors.Join(transfer.ErrLocal, err)
	}
	var text strings.Builder
	label := c.text("state." + result.State)
	if result.Operation == "restore" && result.State == "PENDING" {
		label = c.text("error.restore_pending")
	}
	fmt.Fprintf(&text, "%s\nHEAD: %s", label, displayHead(result.Head))
	if result.CleanupPending {
		fmt.Fprint(&text, "\n", c.text("label.cleanup"))
	}
	if diff := result.Changes; diff != nil {
		for _, changes := range []struct {
			tag   string
			paths []string
		}{{"A", diff.Added}, {"M", diff.Modified}, {"D", diff.Deleted}} {
			for _, path := range changes.paths {
				fmt.Fprintf(&text, "\n%s  %s", changes.tag, strconv.Quote(path))
			}
		}
		if diff.Truncated {
			text.WriteString("\n…")
		}
	}
	return c.result(result, text.String())
}
