package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"rag.local/nas/pkg/adminapi"
)

// send performs one admin request over the daemon's local Unix socket and
// returns the response for the caller to read and close. A body turns the
// request into a JSON request. Failures to obtain any response come back as
// *failure. The language header belongs to this invocation, even when two
// callers use the same socket at the same time.
func (c *cli) send(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	var payload io.Reader
	if body != nil {
		payload = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://ragd"+path, payload)
	if err != nil {
		return nil, &failure{exitRuntime, "request_error", c.t("cli.net.request")}
	}
	req.Header.Set("Accept-Language", c.lang)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	dialer := net.Dialer{Timeout: 3 * time.Second}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, "unix", c.socket)
	}}
	defer transport.CloseIdleConnections()
	client := http.Client{
		Transport: transport, Timeout: 3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	// Local inventory checks can take minutes. Dial remains bounded and the
	// caller can cancel the request while the daemon examines each page.
	switch path {
	case adminapi.MaintenancePath + "verify", adminapi.MaintenancePath + "doctor", adminapi.MaintenancePath + "gc.run", adminapi.MaintenancePath + "reconcile",
		adminapi.MaintenancePath + "backup.verify", adminapi.MaintenancePath + "backup.restore":
		client.Timeout = 0
	}
	res, err := client.Do(req)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return nil, &failure{exitPermission, "permission_denied", c.t("cli.net.permission")}
		}
		return nil, &failure{exitUnavailable, "service_unavailable", c.t("cli.net.unavailable", "socket", c.socket)}
	}
	return res, nil
}

// readBody returns at most max bytes of a response body. It fails when the
// body is longer or cannot be read.
func readBody(res *http.Response, max int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(res.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > max {
		return nil, errors.New("response body exceeds the size limit")
	}
	return body, nil
}

// adminRequest performs a /users or /tokens request and decodes a 2xx body
// as T. Any other status becomes the failure its code prescribes, keeping
// the daemon's error code and message when the body carries them.
func adminRequest[T any](ctx context.Context, c *cli, method, path string, body []byte, max int64) (adminapi.Envelope[T], error) {
	var env adminapi.Envelope[T]
	res, err := c.send(ctx, method, path, body)
	if err != nil {
		return env, err
	}
	defer res.Body.Close()
	raw, readErr := readBody(res, max)
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return env, c.statusFailure(res.StatusCode, res.Status, raw)
	}
	if readErr != nil || json.Unmarshal(raw, &env) != nil || !env.OK || env.Error != nil {
		return env, &failure{exitRuntime, "invalid_response", c.t("cli.net.invalid")}
	}
	return env, nil
}

// statusFailure maps a non-2xx reply to the exit code ADMIN_CLI_SPEC §1
// prescribes, preferring the daemon's error code and message over the
// defaults when the body is an error envelope.
func (c *cli) statusFailure(code int, _ string, raw []byte) *failure {
	f := &failure{exitRuntime, "request_failed", c.t("cli.net.failed", "status", code)}
	switch code {
	case http.StatusBadRequest:
		f = &failure{exitArgument, "invalid_argument", c.t("cli.net.argument")}
	case http.StatusUnauthorized, http.StatusForbidden:
		f = &failure{exitPermission, "permission_denied", c.t("cli.net.refused")}
	case http.StatusNotFound:
		f = &failure{exitRuntime, "not_found", c.t("cli.net.not_found")}
	case http.StatusConflict:
		f = &failure{exitConflict, "conflict", c.t("cli.net.conflict")}
	case http.StatusServiceUnavailable:
		f = &failure{exitUnavailable, "service_unavailable", c.t("cli.net.busy")}
	}
	var env struct{ Error *adminapi.Error }
	if json.Unmarshal(raw, &env) == nil && env.Error != nil {
		if env.Error.Code != "" {
			f.code = env.Error.Code
		}
		if env.Error.Message != "" {
			f.message = env.Error.Message
		}
	}
	return f
}
