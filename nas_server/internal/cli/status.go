package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/spf13/cobra"
	"rag.local/nas/pkg/adminapi"
)

// maxStatusResponse bounds the /status body; anything larger is malformed.
const maxStatusResponse = 16 << 10

func (c *cli) statusCommand() *cobra.Command {
	return &cobra.Command{
		Use: "status", Short: c.t("cli.status.help"), Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := c.checkSocket(); err != nil {
				return err
			}
			result, err := c.queryStatus(cmd.Context())
			if err != nil {
				return err
			}
			if c.asJSON {
				return c.writeJSON(result)
			}
			s := result.Data
			if _, err := fmt.Fprint(c.out, c.t("cli.status.report", "uptime", s.UptimeSeconds, "maintenance", s.Maintenance, "action", s.ExclusiveAction, "connections", s.RemoteConnections, "connectionLimit", s.ConnectionLimit, "requests", s.RemoteRequests, "requestLimit", s.RequestLimit, "rate", s.IOBytesPerSecond, "dbLock", s.MetadataLocked, "volumeLock", s.VolumeLocked)); err != nil {
				return &failure{exitRuntime, "output_error", c.t("cli.net.output")}
			}
			return nil
		},
	}
}

func (c *cli) queryStatus(ctx context.Context) (adminapi.Response, error) {
	var result adminapi.Response
	res, err := c.send(ctx, http.MethodGet, adminapi.StatusPath, nil)
	if err != nil {
		return result, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusForbidden || res.StatusCode == http.StatusUnauthorized {
		return result, &failure{exitPermission, "permission_denied", c.t("cli.net.refused")}
	}
	if res.StatusCode == http.StatusServiceUnavailable {
		return result, &failure{exitUnavailable, "service_unavailable", c.t("cli.net.busy")}
	}
	if res.StatusCode != http.StatusOK {
		return result, &failure{exitRuntime, "request_failed", c.t("cli.net.failed", "status", res.StatusCode)}
	}
	body, err := readBody(res, maxStatusResponse)
	if err != nil || json.Unmarshal(body, &result) != nil || !result.OK || result.Data == nil || result.Data.UptimeSeconds < 0 || result.Error != nil {
		return result, &failure{exitRuntime, "invalid_response", c.t("cli.net.invalid")}
	}
	return result, nil
}
