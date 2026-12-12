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
			ResponseHeaderTimeout:  15 * time.Second,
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

// send consumes and closes the JSON reply. Only the status and headers are
// available to callers. The endpoint bounds any raw request before calling.
func (c *Client) send(ctx context.Context, method, path string, body io.Reader, contentType string, out any, statuses ...int) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, ErrArgument
	}
	// NewRequest recognizes bytes.Reader and would otherwise allow replays.
	req.GetBody = nil
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if c.language != "" {
		req.Header.Set("Accept-Language", c.language)
	}

	// RoundTrip handles a single exchange. In particular, no Location is
	// resolved or followed, even when the redirect points to this origin.
	res, err := c.transport.RoundTrip(req)
	if err != nil {
		return nil, errors.Join(ErrUnavailable, ctx.Err())
	}
	defer res.Body.Close()
	success := slices.Contains(statuses, res.StatusCode)
	if !success && (res.StatusCode < 400 || res.StatusCode > 599) {
		return nil, ErrProtocol
	}
	media, params, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || len(res.Header.Values("Content-Type")) != 1 ||
		params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8") ||
		res.Header.Get("Content-Encoding") != "" || res.ContentLength > maxReplyBytes {
		return nil, ErrProtocol
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxReplyBytes+1))
	if err != nil {
		return nil, errors.Join(ErrUnavailable, ctx.Err())
	}
	if len(data) > maxReplyBytes {
		return nil, ErrProtocol
	}
	if !success {
		failure := &protocol.APIError{Status: res.StatusCode, RetryAfter: res.Header.Get("Retry-After")}
		if !decode(data, failure) || failure.Code == "" || failure.Message == "" {
			return nil, ErrProtocol
		}
		return nil, failure
	}
	if !decode(data, out) {
		return nil, ErrProtocol
	}
	return res, nil
}
