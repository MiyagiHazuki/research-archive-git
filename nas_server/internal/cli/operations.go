package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"rag.local/nas/pkg/adminapi"
)

// maxOperationResponse bounds an /operations reply; anything larger is malformed.
const maxOperationResponse = 16 << 20

// Server-side rules duplicated so ragctl depends on the wire package only:
// repository.ValidName, repository.ValidID (also the session ID) and
// admin.SessionStates.
var (
	repoNamePattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	sessionIDPattern  = regexp.MustCompile(`^[0-9a-f]{32}$`)
	sessionStates     = []string{"CREATED", "RESERVED", "UPLOADING", "VERIFYING", "COMMITTED", "ABORTED", "EXPIRED", "FAILED"}
	destructiveAction = map[string]bool{"user.disable": true, "user.delete": true, "repo.delete": true, "tx.abort": true}
)

// operationRequest posts one operation and returns the raw data of the 2xx
// envelope.
func (c *cli) operationRequest(ctx context.Context, action string, req adminapi.OperationRequest) (json.RawMessage, error) {
	return c.postAction(ctx, adminapi.OperationPath+action, req, maxOperationResponse)
}

// postAction posts one JSON request and returns the raw data of the 2xx
// envelope, at most max bytes. It keeps the body of a refusal, which
// adminRequest discards: a refusal carries structured details, such as the
// occupancy that blocked a quota reduction or the report behind a failed
// diagnosis, and they reach the output as a detailFailure.
func (c *cli) postAction(ctx context.Context, path string, body any, max int64) (json.RawMessage, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, &failure{exitRuntime, "request_error", c.t("cli.net.request")}
	}
	res, err := c.send(ctx, http.MethodPost, path, payload)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	raw, readErr := readBody(res, max)
	if res.StatusCode < 200 || res.StatusCode > 299 {
		base := c.statusFailure(res.StatusCode, res.Status, raw)
		var env struct{ Error *adminapi.Error }
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber() // occupancy near MaxInt64 must round-trip exactly
		if dec.Decode(&env) == nil && env.Error != nil && len(env.Error.Details) > 0 {
			message := c.t("cli.operation.failure_with_details", "message", base.message, "details", c.detailsText(env.Error.Details))
			return nil, &detailFailure{failure: &failure{exit: base.exit, code: base.code, message: message}, details: env.Error.Details}
		}
		return nil, base
	}
	var env struct {
		OK    bool             `json:"ok"`
		Data  json.RawMessage  `json:"data"`
		Error *json.RawMessage `json:"error"`
	}
	if readErr != nil || json.Unmarshal(raw, &env) != nil || !env.OK || env.Error != nil || len(env.Data) == 0 || bytes.Equal(env.Data, []byte("null")) {
		return nil, &failure{exitRuntime, "invalid_response", c.t("cli.operation.invalid_response")}
	}
	return env.Data, nil
}

// runOperation sends one validated operation and prints its reply. header is
// the complete heading of a read-only reply, rendered by the command from
// raw values; a destructive action prints the reported impact naming target
// instead.
func (c *cli) runOperation(cmd *cobra.Command, action string, req adminapi.OperationRequest, header, target string) error {
	if err := c.checkSocket(); err != nil {
		return err
	}
	data, err := c.operationRequest(cmd.Context(), action, req)
	if err != nil {
		return err
	}
	if destructiveAction[action] {
		return c.printImpact(data, action, req, target)
	}
	return c.printOperation(header, data)
}

// operationHeader is the heading of a read-only reply whose target is a raw
// identifier, such as a username, a repository or a session; a reply over a
// class of objects, such as every repository, heads with a template of its
// own that words the class.
func (c *cli) operationHeader(action, target string) string {
	return c.t("cli.operation.header", "action", action, "target", target)
}

// confirmationFlags binds --dry-run and --confirm on a destructive operation
// command; see confirmationCheck.
func (c *cli) confirmationFlags(cmd *cobra.Command, req *adminapi.OperationRequest) func() error {
	return c.confirmationCheck(cmd, &req.DryRun, &req.Confirm)
}

// confirmationCheck binds --dry-run and --confirm and returns a check that
// requires exactly one of them, so nothing destructive is the default.
func (c *cli) confirmationCheck(cmd *cobra.Command, dryRun, confirm *bool) func() error {
	cmd.Flags().BoolVar(dryRun, "dry-run", false, c.t("cli.operation.flag.dry_run"))
	cmd.Flags().BoolVar(confirm, "confirm", false, c.t("cli.operation.flag.confirm"))
	return func() error {
		if *dryRun == *confirm {
			return &failure{exitArgument, "confirmation_required", c.t("cli.operation.confirmation_required")}
		}
		return nil
	}
}

// printImpact emits the reply of a destructive action: the envelope as
// received under --json, or one sentence naming the action, the target and
// the reported counts. The reply must echo the request, or it describes
// another change.
func (c *cli) printImpact(data json.RawMessage, action string, req adminapi.OperationRequest, target string) error {
	var impact adminapi.Impact
	if json.Unmarshal(data, &impact) != nil || impact.Action != action || impact.DryRun != req.DryRun ||
		(req.User != "" && impact.User != req.User) || (req.Repo != "" && impact.Repo != req.Repo) || impact.Session != req.Session {
		return &failure{exitRuntime, "invalid_response", c.t("cli.operation.invalid_response")}
	}
	if c.asJSON {
		return c.writeJSON(adminapi.Envelope[json.RawMessage]{OK: true, Data: &data})
	}
	line := "cli.operation.impact_done"
	if impact.DryRun {
		line = "cli.operation.impact_preview"
	}
	return c.printLine(c.t(line, "action", action, "target", target,
		"repositories", impact.Repositories, "snapshots", impact.Snapshots,
		"sessions", impact.Sessions, "leases", impact.Leases))
}

// printOperation emits the reply of any other operation: the envelope as
// received under --json, or header followed by the data rendered as text.
func (c *cli) printOperation(header string, data json.RawMessage) error {
	if c.asJSON {
		return c.writeJSON(adminapi.Envelope[json.RawMessage]{OK: true, Data: &data})
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber() // nanosecond timestamps exceed float64 precision
	if dec.Decode(&v) != nil || dec.Decode(new(any)) != io.EOF {
		return &failure{exitRuntime, "invalid_response", c.t("cli.operation.invalid_response")}
	}
	if err := c.printLine(header); err != nil {
		return err
	}
	for _, line := range c.operationLines(v, "") {
		if err := c.printLine(line); err != nil {
			return err
		}
	}
	return nil
}

// fieldOrder leads every row and pair list; the other fields follow sorted,
// so the text never depends on the JSON key order of the daemon.
var fieldOrder = []string{"username", "user", "owner", "name", "id", "status", "state", "operation", "repo_id", "base_head", "head", "target",
	"created_ns", "expires_ns", "result", "failure", "repository_count", "quota_bytes", "limit_bytes", "used_bytes", "reserved_bytes",
	"available_bytes", "max_objects", "used_objects", "reserved_objects"}

// identityKeys name the subject of a row; owner and name combine as owner/name.
var identityKeys = []string{"username", "user", "name", "id"}

// operationFieldKeys names the message key of every field label of the
// management reports: quota.show and quota.set, repo.list and repo.inspect,
// tx.list and tx.inspect, and storage.stats with its nested metadata, device
// space and Block tally. Only these structured names are translated; a value
// is shown as sent, and a field without an entry, such as one a newer daemon
// adds, keeps its JSON name.
var operationFieldKeys = map[string]string{
	"username": "cli.operation.field.username", "user": "cli.operation.field.user",
	"owner": "cli.operation.field.owner", "name": "cli.operation.field.name",
	"repo": "cli.operation.field.repo", "repo_id": "cli.operation.field.repo_id",
	"id": "cli.operation.field.id", "status": "cli.operation.field.status", "state": "cli.operation.field.state",
	"operation": "cli.operation.field.operation", "base_head": "cli.operation.field.base_head",
	"head": "cli.operation.field.head", "target": "cli.operation.field.target",
	"created_ns": "cli.operation.field.created_ns", "expires_ns": "cli.operation.field.expires_ns",
	"lease_live": "cli.operation.field.lease_live",
	"result":     "cli.operation.field.result", "failure": "cli.operation.field.failure",
	// quota.show (the rows and the totals) and quota.set
	"users": "cli.operation.field.users", "totals": "cli.operation.field.totals", "overflow": "cli.operation.field.overflow",
	"repository_count": "cli.operation.field.repository_count",
	"quota_bytes":      "cli.operation.field.quota_bytes", "limit_bytes": "cli.operation.field.limit_bytes",
	"used_bytes": "cli.operation.field.used_bytes", "reserved_bytes": "cli.operation.field.reserved_bytes",
	"available_bytes": "cli.operation.field.available_bytes", "max_objects": "cli.operation.field.max_objects",
	"used_objects": "cli.operation.field.used_objects", "reserved_objects": "cli.operation.field.reserved_objects",
	"available_objects": "cli.operation.field.available_objects",
	// repo.list and repo.inspect
	"repos": "cli.operation.field.repos", "owner_status": "cli.operation.field.owner_status",
	"retained_snapshots": "cli.operation.field.retained_snapshots", "commit_count": "cli.operation.field.commit_count",
	"snapshot_objects": "cli.operation.field.snapshot_objects", "blocks": "cli.operation.field.blocks",
	"block_bytes": "cli.operation.field.block_bytes", "active_sessions": "cli.operation.field.active_sessions",
	// tx.list and tx.inspect
	"sessions": "cli.operation.field.sessions", "idempotency_key": "cli.operation.field.idempotency_key",
	"source_commit": "cli.operation.field.source_commit", "part_count": "cli.operation.field.part_count",
	"parts_staged": "cli.operation.field.parts_staged", "staged_objects": "cli.operation.field.staged_objects",
	"staged_bytes": "cli.operation.field.staged_bytes", "objects": "cli.operation.field.objects",
	"blocks_present": "cli.operation.field.blocks_present", "blocks_missing": "cli.operation.field.blocks_missing",
	// storage.stats: the metadata files, the device space and the Block tally
	"volume_configured": "cli.operation.field.volume_configured", "metadata": "cli.operation.field.metadata",
	"volume": "cli.operation.field.volume", "volume_id": "cli.operation.field.volume_id", "same_device": "cli.operation.field.same_device",
	"database_bytes": "cli.operation.field.database_bytes", "database_apparent_bytes": "cli.operation.field.database_apparent_bytes",
	"wal_bytes": "cli.operation.field.wal_bytes", "shm_bytes": "cli.operation.field.shm_bytes", "allocated_bytes": "cli.operation.field.allocated_bytes",
	"foreign_files": "cli.operation.field.foreign_files", "staged_payload_bytes": "cli.operation.field.staged_payload_bytes",
	"space": "cli.operation.field.space", "capacity_bytes": "cli.operation.field.capacity_bytes", "margin_bytes": "cli.operation.field.margin_bytes",
	"usable_bytes": "cli.operation.field.usable_bytes",
	"namespaces":   "cli.operation.field.namespaces", "shards": "cli.operation.field.shards",
	"registered_blocks": "cli.operation.field.registered_blocks", "registered_bytes": "cli.operation.field.registered_bytes",
	"protected_blocks": "cli.operation.field.protected_blocks", "protected_bytes": "cli.operation.field.protected_bytes",
	"unreferenced_blocks": "cli.operation.field.unreferenced_blocks", "unreferenced_bytes": "cli.operation.field.unreferenced_bytes",
	"pending_blocks": "cli.operation.field.pending_blocks", "pending_bytes": "cli.operation.field.pending_bytes",
	"orphan_blocks": "cli.operation.field.orphan_blocks", "orphan_bytes": "cli.operation.field.orphan_bytes",
	"temporary_files": "cli.operation.field.temporary_files", "temporary_bytes": "cli.operation.field.temporary_bytes",
	"foreign_entries":  "cli.operation.field.foreign_entries",
	"inventory_blocks": "cli.operation.field.inventory_blocks", "inventory_bytes": "cli.operation.field.inventory_bytes",
	"missing_blocks": "cli.operation.field.missing_blocks", "missing_bytes": "cli.operation.field.missing_bytes",
}

func (c *cli) fieldLabel(k string) string {
	if key, ok := operationFieldKeys[k]; ok {
		return c.t(key)
	}
	return k
}

func orderedKeys(m map[string]any) []string {
	rank := func(k string) int {
		if i := slices.Index(fieldOrder, k); i >= 0 {
			return i
		}
		return len(fieldOrder)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int {
		if ra, rb := rank(a), rank(b); ra != rb {
			return ra - rb
		}
		return strings.Compare(a, b)
	})
	return keys
}

// operationLines renders data as deterministic text: an array is one row per
// element in sorted order, an object is field/value pairs with the fields of
// fieldOrder first, and a nested value is indented under its field.
func (c *cli) operationLines(v any, indent string) []string {
	switch x := v.(type) {
	case []any:
		if len(x) == 0 {
			return []string{indent + c.t("cli.operation.no_data")}
		}
		lines := make([]string, 0, len(x))
		for _, item := range x {
			if obj, ok := item.(map[string]any); ok {
				lines = append(lines, indent+c.objectRow(obj))
			} else {
				lines = append(lines, indent+c.valueText(item, ""))
			}
		}
		slices.Sort(lines)
		return lines
	case map[string]any:
		if len(x) == 0 {
			return []string{indent + c.t("cli.operation.no_data")}
		}
		var lines []string
		for _, k := range orderedKeys(x) {
			label := indent + c.fieldLabel(k) + c.t("cli.operation.label_separator")
			switch val := x[k].(type) {
			case map[string]any, []any:
				lines = append(lines, label)
				lines = append(lines, c.operationLines(val, indent+"  ")...)
			default:
				lines = append(lines, label+c.valueText(val, k))
			}
		}
		return lines
	default:
		return []string{indent + c.valueText(v, "")}
	}
}

// objectRow is one array element: its identity field leads, then the other
// fields as label and value. An element without an identity is pairs only.
func (c *cli) objectRow(obj map[string]any) string {
	keys := orderedKeys(obj)
	subject, rest := "", keys
	_, hasOwner := obj["owner"]
	_, hasName := obj["name"]
	if hasOwner && hasName {
		subject, rest = c.valueText(obj["owner"], "owner")+"/"+c.valueText(obj["name"], "name"),
			slices.DeleteFunc(slices.Clone(keys), func(k string) bool { return k == "owner" || k == "name" })
	} else {
		for _, k := range identityKeys {
			if _, ok := obj[k]; ok {
				subject, rest = c.valueText(obj[k], k), slices.DeleteFunc(slices.Clone(keys), func(o string) bool { return o == k })
				break
			}
		}
	}
	pairs := make([]string, 0, len(rest))
	for _, k := range rest {
		pairs = append(pairs, c.t("cli.operation.pair", "label", c.fieldLabel(k), "value", c.valueText(obj[k], k)))
	}
	if len(pairs) == 0 {
		return subject
	}
	joined := strings.Join(pairs, c.t("cli.operation.pair_separator"))
	if subject == "" {
		return joined
	}
	return c.t("cli.operation.row", "subject", subject, "pairs", joined)
}

// detailsText renders the details of a refusal: keys sorted, values as in valueText.
func (c *cli) detailsText(m map[string]any) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	pairs := make([]string, 0, len(keys))
	for _, k := range keys {
		pairs = append(pairs, c.t("cli.operation.detail_pair", "key", k, "value", c.valueText(m[k], k)))
	}
	return strings.Join(pairs, c.t("cli.operation.pair_separator"))
}

// valueText renders a decoded JSON value: timestamps as unambiguous UTC,
// numbers exactly as sent, nested values as compact JSON.
func (c *cli) valueText(v any, key string) string {
	switch x := v.(type) {
	case nil:
		return c.t("cli.operation.nil_value")
	case json.Number:
		if strings.HasSuffix(key, "_ns") {
			if n, err := strconv.ParseInt(x.String(), 10, 64); err == nil {
				return time.Unix(0, n).UTC().Format(time.RFC3339Nano)
			}
		}
		return x.String()
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return c.t("cli.operation.unrenderable")
	}
	return string(b)
}

// quotaCommand builds `ragctl quota`: set and show.
func (c *cli) quotaCommand() *cobra.Command {
	quota := &cobra.Command{
		Use: "quota", Short: c.t("cli.quota.short"), Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			return &failure{exitArgument, "invalid_argument", c.t("cli.quota.subcommand_required")}
		},
	}
	quota.AddCommand(c.quotaSetCommand(), c.quotaShowCommand())
	return quota
}

func (c *cli) quotaSetCommand() *cobra.Command {
	var limit, maxObjects string
	cmd := &cobra.Command{
		Use: "set <username> --limit <size> [--max-objects <n>]", Short: c.t("cli.quota.set.short"),
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !adminapi.ValidUsername(args[0]) {
				return c.invalidUsername(args[0])
			}
			limitBytes, err := c.parseSize("--limit", limit)
			if err != nil {
				return err
			}
			req := adminapi.OperationRequest{User: args[0], LimitBytes: &limitBytes}
			if cmd.Flags().Changed("max-objects") {
				objects, err := c.parseMaxObjects(maxObjects)
				if err != nil {
					return err
				}
				req.MaxObjects = &objects
			}
			return c.runOperation(cmd, "quota.set", req, c.operationHeader("quota.set", args[0]), "")
		},
	}
	cmd.Flags().StringVar(&limit, "limit", "", c.t("cli.quota.set.flag.limit"))
	cmd.Flags().StringVar(&maxObjects, "max-objects", "", c.t("cli.quota.set.flag.max_objects"))
	return cmd
}

func (c *cli) quotaShowCommand() *cobra.Command {
	return &cobra.Command{
		Use: "show [username]", Short: c.t("cli.quota.show.short"), Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			req, header := adminapi.OperationRequest{}, c.t("cli.quota.show.header.all", "action", "quota.show")
			if len(args) == 1 {
				if !adminapi.ValidUsername(args[0]) {
					return c.invalidUsername(args[0])
				}
				req.User, header = args[0], c.operationHeader("quota.show", args[0])
			}
			return c.runOperation(cmd, "quota.show", req, header, "")
		},
	}
}

// storageCommand builds `ragctl storage`: stats.
func (c *cli) storageCommand() *cobra.Command {
	storage := &cobra.Command{
		Use: "storage", Short: c.t("cli.storage.short"), Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			return &failure{exitArgument, "invalid_argument", c.t("cli.storage.subcommand_required")}
		},
	}
	storage.AddCommand(&cobra.Command{
		Use: "stats", Short: c.t("cli.storage.stats.short"),
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return c.runOperation(cmd, "storage.stats", adminapi.OperationRequest{}, c.t("cli.storage.stats.header", "action", "storage.stats"), "")
		},
	})
	return storage
}

// repoCommand builds `ragctl repo`: list, inspect and delete.
func (c *cli) repoCommand() *cobra.Command {
	repo := &cobra.Command{
		Use: "repo", Short: c.t("cli.repo.short"), Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			return &failure{exitArgument, "invalid_argument", c.t("cli.repo.subcommand_required")}
		},
	}
	repo.AddCommand(c.repoListCommand(), c.repoInspectCommand(), c.repoDeleteCommand())
	return repo
}

func (c *cli) repoListCommand() *cobra.Command {
	var user string
	cmd := &cobra.Command{
		Use: "list [--user <username>]", Short: c.t("cli.repo.list.short"), Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			req, header := adminapi.OperationRequest{}, c.t("cli.repo.list.header.all", "action", "repo.list")
			if cmd.Flags().Changed("user") {
				if !adminapi.ValidUsername(user) {
					return c.invalidUsername(user)
				}
				req.User, header = user, c.t("cli.repo.list.header.user", "action", "repo.list", "username", user)
			}
			return c.runOperation(cmd, "repo.list", req, header, "")
		},
	}
	cmd.Flags().StringVar(&user, "user", "", c.t("cli.repo.list.flag.user"))
	return cmd
}

func (c *cli) repoInspectCommand() *cobra.Command {
	return &cobra.Command{
		Use: "inspect <user>/<repo>", Short: c.t("cli.repo.inspect.short"), Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			owner, name, err := c.parseRepoRef(args[0])
			if err != nil {
				return err
			}
			return c.runOperation(cmd, "repo.inspect", adminapi.OperationRequest{User: owner, Repo: name}, c.operationHeader("repo.inspect", owner+"/"+name), "")
		},
	}
}

func (c *cli) repoDeleteCommand() *cobra.Command {
	var req adminapi.OperationRequest
	cmd := &cobra.Command{Use: "delete <user>/<repo> (--dry-run | --confirm)", Args: cobra.ExactArgs(1)}
	check := c.confirmationFlags(cmd, &req)
	cmd.Short = c.t("cli.repo.delete.short")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		owner, name, err := c.parseRepoRef(args[0])
		if err != nil {
			return err
		}
		req.User, req.Repo = owner, name
		if err := check(); err != nil {
			return err
		}
		return c.runOperation(cmd, "repo.delete", req, "", owner+"/"+name)
	}
	return cmd
}

// txCommand builds `ragctl tx`: list, inspect and abort.
func (c *cli) txCommand() *cobra.Command {
	tx := &cobra.Command{
		Use: "tx", Short: c.t("cli.tx.short"), Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			return &failure{exitArgument, "invalid_argument", c.t("cli.tx.subcommand_required")}
		},
	}
	tx.AddCommand(c.txListCommand(), c.txInspectCommand(), c.txAbortCommand())
	return tx
}

func (c *cli) txListCommand() *cobra.Command {
	var state string
	cmd := &cobra.Command{
		Use: "list [--state <state>]", Short: c.t("cli.tx.list.short"), Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			req, header := adminapi.OperationRequest{}, c.t("cli.tx.list.header.all", "action", "tx.list")
			if cmd.Flags().Changed("state") {
				s, err := c.parseState(state)
				if err != nil {
					return err
				}
				req.State, header = s, c.t("cli.tx.list.header.state", "action", "tx.list", "state", s)
			}
			return c.runOperation(cmd, "tx.list", req, header, "")
		},
	}
	cmd.Flags().StringVar(&state, "state", "", c.t("cli.tx.list.flag.state", "states", c.sessionStateList()))
	return cmd
}

func (c *cli) txInspectCommand() *cobra.Command {
	return &cobra.Command{
		Use: "inspect <session_id>", Short: c.t("cli.tx.inspect.short"), Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := c.checkSessionID(args[0]); err != nil {
				return err
			}
			return c.runOperation(cmd, "tx.inspect", adminapi.OperationRequest{Session: args[0]}, c.operationHeader("tx.inspect", args[0]), "")
		},
	}
}

func (c *cli) txAbortCommand() *cobra.Command {
	var req adminapi.OperationRequest
	cmd := &cobra.Command{Use: "abort <session_id> (--dry-run | --confirm)", Args: cobra.ExactArgs(1)}
	check := c.confirmationFlags(cmd, &req)
	cmd.Short = c.t("cli.tx.abort.short")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if err := c.checkSessionID(args[0]); err != nil {
			return err
		}
		req.Session = args[0]
		if err := check(); err != nil {
			return err
		}
		return c.runOperation(cmd, "tx.abort", req, "", args[0])
	}
	return cmd
}

// sessionStateList joins the session states with the list separator.
func (c *cli) sessionStateList() string {
	return strings.Join(sessionStates, c.t("cli.tx.states_separator"))
}

// parseRepoRef splits <user>/<repo> at its only slash and validates both parts.
func (c *cli) parseRepoRef(ref string) (string, string, error) {
	owner, name, found := strings.Cut(ref, "/")
	switch {
	case !found || strings.Contains(name, "/"):
		return "", "", &failure{exitArgument, "invalid_repository", c.t("cli.repo.ref_required")}
	case !adminapi.ValidUsername(owner):
		return "", "", c.invalidUsername(owner)
	case !repoNamePattern.MatchString(name):
		return "", "", &failure{exitArgument, "invalid_repository", c.t("cli.repo.invalid_name")}
	}
	return owner, name, nil
}

func (c *cli) checkSessionID(sid string) error {
	if !sessionIDPattern.MatchString(sid) {
		return &failure{exitArgument, "invalid_session_id", c.t("cli.tx.invalid_session_id")}
	}
	return nil
}

// parseState accepts a session state in any letter case and returns the
// daemon's spelling.
func (c *cli) parseState(s string) (string, error) {
	state := strings.ToUpper(s)
	if !slices.Contains(sessionStates, state) {
		return "", &failure{exitArgument, "invalid_state", c.t("cli.tx.state_invalid", "states", c.sessionStateList())}
	}
	return state, nil
}
