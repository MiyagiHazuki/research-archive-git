package cli

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"rag.local/client/internal/protocol"
	"rag.local/client/internal/remote"
	"rag.local/nas/pkg/objectfmt"
)

func (c *cli) capabilities() *cobra.Command {
	return &cobra.Command{Use: "capabilities", Short: "capabilities", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return c.request(cmd, func(ctx context.Context, client *remote.Client) error {
				v, err := client.Capabilities(ctx)
				if err != nil {
					return err
				}
				status := c.text("label.disabled")
				if v.TransfersEnabled {
					status = c.text("label.enabled")
				}
				return c.result(v, fmt.Sprintf("%s: %d\n%s: %d\n%s: %s\n%s: %s\n%s: %d",
					c.text("label.protocol"), v.ProtocolVersion, c.text("label.format"), v.ObjectFormatVersion,
					c.text("label.transfer"), status, c.text("label.chunking"), v.Chunking.Profile,
					c.text("label.block"), v.MaxBlockBytes))
			})
		},
	}
}

func (c *cli) quota() *cobra.Command {
	return &cobra.Command{Use: "quota", Short: "quota", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return c.request(cmd, func(ctx context.Context, client *remote.Client) error {
				q, err := client.Quota(ctx)
				if err != nil {
					return err
				}
				maxObjects := c.text("label.unlimited")
				if q.MaxObjects != nil {
					maxObjects = strconv.FormatInt(*q.MaxObjects, 10)
				}
				used, reserved, limit := c.text("label.used"), c.text("label.reserved"), c.text("label.limit")
				return c.result(q, fmt.Sprintf("%s: %s %d, %s %d, %s %d, %s %d\n%s: %s %d, %s %d, %s %s",
					c.text("label.bytes"), used, q.UsedBytes, reserved, q.ReservedBytes,
					c.text("label.available"), q.AvailableBytes, limit, q.LimitBytes,
					c.text("label.objects"), used, q.UsedObjects, reserved, q.ReservedObjects, limit, maxObjects))
			})
		},
	}
}

func (c *cli) repos() *cobra.Command {
	repo := c.group("repo", "repo")
	var confirm bool
	remove := &cobra.Command{Use: "delete ID", Short: "repo.delete", Args: repoID,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !confirm {
				return errConfirm
			}
			return c.request(cmd, func(ctx context.Context, client *remote.Client) error {
				impact, err := client.DeleteRepo(ctx, args[0])
				if err != nil {
					return err
				}
				return c.result(impact, c.text("label.deleted")+": "+args[0])
			})
		},
	}
	remove.Flags().BoolVar(&confirm, "confirm", false, "flag.confirm")
	create := &cobra.Command{Use: "create NAME", Short: "repo.create", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !protocol.ValidName(args[0]) {
				return errName
			}
			return c.request(cmd, func(ctx context.Context, client *remote.Client) error {
				return c.showRepo(client.CreateRepo(ctx, args[0]))
			})
		},
	}
	get := &cobra.Command{Use: "get ID", Short: "repo.get", Args: repoID,
		RunE: func(cmd *cobra.Command, args []string) error {
			return c.request(cmd, func(ctx context.Context, client *remote.Client) error {
				return c.showRepo(client.GetRepo(ctx, args[0]))
			})
		},
	}
	head := &cobra.Command{Use: "head ID", Short: "repo.head", Args: repoID,
		RunE: func(cmd *cobra.Command, args []string) error {
			return c.request(cmd, func(ctx context.Context, client *remote.Client) error {
				h, err := client.RepoHead(ctx, args[0])
				if err != nil {
					return err
				}
				return c.result(h, "HEAD: "+displayHead(h.Head))
			})
		},
	}
	repo.AddCommand(c.listRepos(), create, get, head, remove)
	return repo
}

func repoID(_ *cobra.Command, args []string) error {
	if len(args) != 1 || !protocol.ValidRepoID(args[0]) {
		return errRepoID
	}
	return nil
}

func displayHead(head *objectfmt.ID) string {
	if head == nil {
		return "-"
	}
	return head.String()
}

func (c *cli) showRepo(r protocol.Repo, err error) error {
	if err != nil {
		return err
	}
	return c.result(r, fmt.Sprintf("%s/%s\nID: %s\nHEAD: %s", r.Owner, r.Name, r.ID, displayHead(r.Head)))
}

func (c *cli) listRepos() *cobra.Command {
	var limit int
	var cursor string
	list := &cobra.Command{Use: "list", Short: "repo.list", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if limit < 1 || limit > protocol.MaxListLimit || cmd.Flags().Changed("cursor") && !protocol.ValidRepoID(cursor) {
				return errPage
			}
			return c.request(cmd, func(ctx context.Context, client *remote.Client) error {
				page, err := client.ListRepos(ctx, cursor, limit)
				if err != nil {
					return err
				}
				var lines []string
				if len(page.Repos) == 0 {
					lines = append(lines, c.text("label.empty"))
				} else {
					lines = append(lines, "ID\t"+c.text("label.owner")+"/"+c.text("label.name")+"\tHEAD")
					for _, r := range page.Repos {
						lines = append(lines, fmt.Sprintf("%s\t%s/%s\t%s", r.ID, r.Owner, r.Name, displayHead(r.Head)))
					}
				}
				if page.NextCursor != nil {
					lines = append(lines, c.text("label.next")+": --cursor "+*page.NextCursor)
				}
				return c.result(page, strings.Join(lines, "\n"))
			})
		},
	}
	list.Flags().IntVar(&limit, "limit", protocol.DefaultListLimit, "flag.limit")
	list.Flags().StringVar(&cursor, "cursor", "", "flag.cursor")
	return list
}
