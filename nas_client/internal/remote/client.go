// Package remote performs individual HTTPS exchanges with one ragd origin.
package remote

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"rag.local/client/internal/protocol"
)

var (
	ErrArgument     = errors.New("invalid remote argument")
	ErrUnavailable  = errors.New("remote exchange failed")
	ErrProtocol     = errors.New("invalid remote response")
	ErrIncompatible = errors.New("incompatible remote API")
)

const (
	apiPrefix = "/api/v1"
	// DefaultTimeout bounds a command, or one exchange for callers that
	// have not supplied their own deadline.
	DefaultTimeout = time.Hour
	// A full page of 256 repositories, including names, owners and HEADs,
	// takes less than 72 KiB in the server's compact JSON encoding.
	maxReplyBytes = 128 << 10
)

var bearer = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)

type Client struct {
	base, token, language string
	transport             *http.Transport
}

// New constructs a client without making requests. A nil pool selects the
// system roots. Call Close when the command is done with the client.
func New(origin, token, language string, roots *x509.CertPool) (*Client, error) {
	if !protocol.ValidOrigin(origin) || len(token) > 4096 || !bearer.MatchString(token) || language != "" && !validLanguage(language) {
		return nil, ErrArgument
	}
	return &Client{
		base: strings.TrimSuffix(origin, "/") + apiPrefix, token: token, language: language,
		transport: &http.Transport{
			// A nil Proxy keeps this single-origin client independent of the environment.
			DialContext:            (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
			ForceAttemptHTTP2:      true,
			DisableCompression:     true,
			TLSHandshakeTimeout:    10 * time.Second,
			IdleConnTimeout:        30 * time.Second,
			MaxResponseHeaderBytes: 32 << 10,
		},
	}, nil
}

// Close releases idle connections without interrupting active requests.
func (c *Client) Close() { c.transport.CloseIdleConnections() }

func (c *Client) exchange(ctx context.Context, method, path string, input any, status int, out any) (http.Header, error) {
	var body io.Reader
	var contentType string
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil || len(data) > 4096 {
			return nil, ErrArgument
		}
		body, contentType = bytes.NewReader(data), "application/json"
	} else if method == http.MethodDelete {
		body = emptyBody()
	}
	res, err := c.send(ctx, method, path, body, contentType, out, status)
	if err != nil {
		return nil, err
	}
	return res.Header, nil
}

// An empty, non-rewindable body keeps the transport from replaying a GET
// on a reused connection or an empty mutation over HTTP/2.
func emptyBody() io.Reader { return io.NopCloser(http.NoBody) }

// The caller's deadline covers the wait for headers and the entire body.
// A separate transport timer would silently cut short a longer --timeout.
func exchangeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, DefaultTimeout)
}

// send consumes and closes the JSON reply. Only the status and headers are
// available to callers. The endpoint bounds any raw request before calling.
func (c *Client) send(ctx context.Context, method, path string, body io.Reader, contentType string, out any, statuses ...int) (*http.Response, error) {
	ctx, cancel := exchangeContext(ctx)
	defer cancel()
	req, err := c.newRequest(ctx, method, path, body, contentType, "application/json")
	if err != nil {
		return nil, err
	}
	res, err := c.roundTrip(req, statuses...)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if err := readJSON(ctx, res, out); err != nil {
		return nil, err
	}
	return res, nil
}

func (c *Client) newRequest(ctx context.Context, method, path string, body io.Reader, contentType, accept string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, ErrArgument
	}
	// NewRequest recognizes bytes.Reader and would otherwise allow replays.
	req.GetBody = nil
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", accept)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if c.language != "" {
		req.Header.Set("Accept-Language", c.language)
	}
	return req, nil
}

// roundTrip leaves only a successful body open. Refusals, including those on
// binary endpoints, use the same bounded JSON envelope. Never follow Location.
func (c *Client) roundTrip(req *http.Request, statuses ...int) (*http.Response, error) {
	res, err := c.transport.RoundTrip(req)
	if err != nil {
		return nil, errors.Join(ErrUnavailable, req.Context().Err())
	}
	if slices.Contains(statuses, res.StatusCode) {
		return res, nil
	}
	defer res.Body.Close()
	if res.StatusCode < 400 || res.StatusCode > 599 {
		return nil, ErrProtocol
	}
	failure := &protocol.APIError{Status: res.StatusCode, RetryAfter: res.Header.Get("Retry-After")}
	if err := readJSON(req.Context(), res, failure); err != nil {
		return nil, err
	}
	if failure.Code == "" || failure.Message == "" {
		return nil, ErrProtocol
	}
	return nil, failure
}

func readJSON(ctx context.Context, res *http.Response, out any) error {
	limit := int64(maxReplyBytes)
	switch out.(type) {
	case *protocol.ManifestPage, *protocol.CommitPage:
		// A 4 MiB metadata page exceeds 5 MiB in Base64. A full history
		// page can contain 256 JSON-escaped 4096-byte messages.
		limit = 8 << 20
	}
	media, params, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || len(res.Header.Values("Content-Type")) != 1 ||
		params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8") ||
		len(res.Header.Values("Content-Encoding")) != 0 || res.ContentLength > limit {
		return ErrProtocol
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return errors.Join(ErrUnavailable, ctx.Err())
	}
	if int64(len(data)) > limit || !decode(data, out) {
		return ErrProtocol
	}
	return nil
}
