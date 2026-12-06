package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"

	"github.com/spf13/cobra"
	"rag.local/nas/pkg/adminapi"
)

// Bounds on /users response bodies; anything larger is a malformed response.
const (
	maxUserResponse  = 64 << 10
	maxUsersResponse = 16 << 20
)

// quotaUnits maps each accepted --quota unit to its size in bytes.
var quotaUnits = map[string]uint64{
	"B":  1,
	"KB": 1_000, "MB": 1_000_000, "GB": 1_000_000_000, "TB": 1_000_000_000_000,
	"KiB": 1 << 10, "MiB": 1 << 20, "GiB": 1 << 30, "TiB": 1 << 40,
}

// userCommand builds `ragctl user`: create, list, inspect, disable, enable and delete.
func (c *cli) userCommand() *cobra.Command {
	user := &cobra.Command{
		Use: "user", Short: c.t("cli.user.short"), Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			return &failure{exitArgument, "invalid_argument", c.t("cli.user.subcommand_required")}
		},
	}
	user.AddCommand(c.userCreateCommand(), c.userListCommand(), c.userInspectCommand(), c.userEnableCommand(), c.userDisableCommand(), c.userDeleteCommand())
	return user
}

func (c *cli) userCreateCommand() *cobra.Command {
	var quota, maxObjects string
	cmd := &cobra.Command{
		Use: "create <username> --quota <size> [--max-objects <n>]", Short: c.t("cli.user.create.short"),
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if !adminapi.ValidUsername(name) {
				return c.invalidUsername(name)
			}
			quotaBytes, err := c.parseSize("--quota", quota)
			if err != nil {
				return err
			}
			req := adminapi.CreateUserRequest{Username: name, QuotaBytes: quotaBytes}
			if cmd.Flags().Changed("max-objects") {
				limit, err := c.parseMaxObjects(maxObjects)
				if err != nil {
					return err
				}
				req.MaxObjects = &limit
			}
			if err := c.checkSocket(); err != nil {
				return err
			}
			env, err := c.createUser(cmd.Context(), req)
			if err != nil {
				return err
			}
			return c.printUser(env, "cli.user.created_line")
		},
	}
	cmd.Flags().StringVar(&quota, "quota", "", c.t("cli.user.create.flag.quota"))
	cmd.Flags().StringVar(&maxObjects, "max-objects", "", c.t("cli.user.create.flag.max_objects"))
	return cmd
}

func (c *cli) userListCommand() *cobra.Command {
	return &cobra.Command{
		Use: "list", Short: c.t("cli.user.list.short"), Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := c.checkSocket(); err != nil {
				return err
			}
			users, err := c.listUsers(cmd.Context())
			if err != nil {
				return err
			}
			if c.asJSON {
				return c.writeJSON(adminapi.Envelope[[]adminapi.User]{OK: true, Data: &users})
			}
			if len(users) == 0 {
				return c.printLine(c.t("cli.user.list.empty"))
			}
			for _, u := range users {
				if err := c.printLine(c.t("cli.user.list.line", c.userArgs(u)...)); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func (c *cli) userInspectCommand() *cobra.Command {
	return &cobra.Command{
		Use: "inspect <username>", Short: c.t("cli.user.inspect.short"), Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !adminapi.ValidUsername(args[0]) {
				return c.invalidUsername(args[0])
			}
			if err := c.checkSocket(); err != nil {
				return err
			}
			env, err := c.inspectUser(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return c.printUser(env, "cli.user.line")
		},
	}
}

// userEnableCommand re-enables a disabled account; tokens revoked while it
// was disabled stay revoked.
func (c *cli) userEnableCommand() *cobra.Command {
	return &cobra.Command{
		Use: "enable <username>", Short: c.t("cli.user.enable.short"), Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !adminapi.ValidUsername(args[0]) {
				return c.invalidUsername(args[0])
			}
			return c.runOperation(cmd, "user.enable", adminapi.OperationRequest{User: args[0]}, c.operationHeader("user.enable", args[0]), "")
		},
	}
}

// userDisableCommand fences the account: no new session, active transfers
// are aborted, then reservations and leases are released.
func (c *cli) userDisableCommand() *cobra.Command {
	var req adminapi.OperationRequest
	cmd := &cobra.Command{Use: "disable <username> (--dry-run | --confirm)", Args: cobra.ExactArgs(1)}
	check := c.confirmationFlags(cmd, &req)
	cmd.Short = c.t("cli.user.disable.short")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if !adminapi.ValidUsername(args[0]) {
			return c.invalidUsername(args[0])
		}
		req.User = args[0]
		if err := check(); err != nil {
			return err
		}
		return c.runOperation(cmd, "user.disable", req, "", args[0])
	}
	return cmd
}

// userDeleteCommand removes the account with every repository it owns.
func (c *cli) userDeleteCommand() *cobra.Command {
	var req adminapi.OperationRequest
	cmd := &cobra.Command{Use: "delete <username> (--dry-run | --confirm)", Args: cobra.ExactArgs(1)}
	check := c.confirmationFlags(cmd, &req)
	cmd.Short = c.t("cli.user.delete.short")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if !adminapi.ValidUsername(args[0]) {
			return c.invalidUsername(args[0])
		}
		req.User = args[0]
		if err := check(); err != nil {
			return err
		}
		return c.runOperation(cmd, "user.delete", req, "", args[0])
	}
	return cmd
}

// createUser posts the typed request and returns the 201 envelope.
func (c *cli) createUser(ctx context.Context, req adminapi.CreateUserRequest) (adminapi.Envelope[adminapi.User], error) {
	body, err := json.Marshal(req)
	if err != nil {
		return adminapi.Envelope[adminapi.User]{}, &failure{exitRuntime, "request_error", c.t("cli.net.request")}
	}
	return c.oneUser(ctx, http.MethodPost, adminapi.UsersPath, body, req.Username)
}

func (c *cli) inspectUser(ctx context.Context, name string) (adminapi.Envelope[adminapi.User], error) {
	return c.oneUser(ctx, http.MethodGet, adminapi.UsersPath+"/"+url.PathEscape(name), nil, name)
}

// oneUser runs a request about one named user and rejects an envelope that
// describes somebody else.
func (c *cli) oneUser(ctx context.Context, method, path string, body []byte, name string) (adminapi.Envelope[adminapi.User], error) {
	env, err := adminRequest[adminapi.User](ctx, c, method, path, body, maxUserResponse)
	if err != nil {
		return env, err
	}
	if env.Data == nil || env.Data.Username != name {
		return env, &failure{exitRuntime, "invalid_response", c.t("cli.user.invalid_response")}
	}
	return env, nil
}

func (c *cli) listUsers(ctx context.Context) ([]adminapi.User, error) {
	env, err := adminRequest[[]adminapi.User](ctx, c, http.MethodGet, adminapi.UsersPath, nil, maxUsersResponse)
	if err != nil {
		return nil, err
	}
	if env.Data == nil {
		return []adminapi.User{}, nil // Go encodes a nil slice as null
	}
	return *env.Data, nil
}

// printUser emits a single-user envelope: as received under --json, or as
// one line of the given template naming the user, quota, object limit and
// status.
func (c *cli) printUser(env adminapi.Envelope[adminapi.User], line string) error {
	if c.asJSON {
		return c.writeJSON(env)
	}
	return c.printLine(c.t(line, c.userArgs(*env.Data)...))
}

// userArgs supplies the facts of one account to its complete sentence: the
// quota in bytes, the repository count, the status and the object limit
// when one is set. An empty limit leaves the limit clause out; a set limit
// is shown as sent, zero included.
func (c *cli) userArgs(u adminapi.User) []any {
	limit := ""
	if u.MaxObjects != nil {
		limit = strconv.FormatInt(*u.MaxObjects, 10)
	}
	return []any{"username", u.Username, "quota", u.QuotaBytes, "max_objects", limit, "repositories", u.RepositoryCount, "status", u.Status}
}

func (c *cli) printLine(line string) error {
	if _, err := fmt.Fprintln(c.out, line); err != nil {
		return &failure{exitRuntime, "output_error", c.t("cli.error.output")}
	}
	return nil
}

// invalidUsername rejects a username argument; it names the value because a
// username is not a secret.
func (c *cli) invalidUsername(name string) error {
	return &failure{exitArgument, "invalid_username", c.t("cli.user.invalid_username", "username", name)}
}

// parseSize converts a byte-size flag value to bytes: a bare integer or one
// followed by B is a byte count, KB/MB/GB/TB are powers of 1000 and
// KiB/MiB/GiB/TiB powers of 1024. Empty, signed, fractional, zero,
// unknown-unit and out-of-range values are rejected as argument errors.
func (c *cli) parseSize(flag, s string) (int64, error) {
	if s == "" {
		return 0, &failure{exitArgument, "invalid_quota", c.t("cli.size.required", "flag", flag)}
	}
	end := 0
	for end < len(s) && '0' <= s[end] && s[end] <= '9' {
		end++
	}
	digits, unit := s[:end], s[end:]
	if unit == "" {
		unit = "B"
	}
	factor, known := quotaUnits[unit]
	if digits == "" || !known {
		return 0, &failure{exitArgument, "invalid_quota", c.t("cli.size.invalid", "flag", flag, "value", s)}
	}
	n, err := strconv.ParseUint(digits, 10, 64)
	if err != nil || n > math.MaxInt64/factor {
		return 0, &failure{exitArgument, "invalid_quota", c.t("cli.size.out_of_range", "flag", flag, "value", s)}
	}
	if n == 0 {
		return 0, &failure{exitArgument, "invalid_quota", c.t("cli.size.positive", "flag", flag)}
	}
	return int64(n * factor), nil
}

// parseMaxObjects converts --max-objects, which must be a positive integer.
func (c *cli) parseMaxObjects(s string) (int64, error) {
	n, err := strconv.ParseUint(s, 10, 63)
	if err != nil || n == 0 {
		return 0, &failure{exitArgument, "invalid_max_objects", c.t("cli.max_objects.invalid", "value", s)}
	}
	return int64(n), nil
}
