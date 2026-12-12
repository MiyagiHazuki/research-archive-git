package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"rag.local/client/internal/protocol"
	"rag.local/nas/pkg/objectfmt"
)

// Pull pins a target without recording a base commit or a write result.
func validPull(s protocol.Session) bool {
	return validSessionID(s.ID) && protocol.ValidRepoID(s.RepoID) && s.Operation == "pull" &&
		s.CreatedNS > 0 && s.ExpiresNS > s.CreatedNS && s.BaseHead == nil && s.Result == nil && s.Failure == nil
}

// CreatePull pins the selected commit, or the repository's current HEAD if
// commit is nil. There is no idempotency key for this operation.
func (c *Client) CreatePull(ctx context.Context, repo string, commit *objectfmt.ID) (protocol.Session, error) {
	if !protocol.ValidRepoID(repo) {
		return protocol.Session{}, ErrArgument
	}
	in := struct {
		Commit *objectfmt.ID `json:"commit,omitempty"`
	}{commit}
	var s protocol.Session
	headers, err := c.exchange(ctx, http.MethodPost, "/repos/"+repo+"/pulls", in, http.StatusCreated, &s)
	if err != nil {
		return protocol.Session{}, err
	}
	location := headers.Values("Location")
	if !validPull(s) || s.RepoID != repo || s.State != "RESERVED" || commit != nil && s.Target != *commit ||
		len(location) > 1 || len(location) == 1 && location[0] != apiPrefix+"/pulls/"+s.ID {
		return protocol.Session{}, ErrProtocol
	}
	return s, nil
}

func (c *Client) pullSession(ctx context.Context, method, sid, suffix string, states ...string) (protocol.Session, error) {
	if !validSessionID(sid) {
		return protocol.Session{}, ErrArgument
	}
	var s protocol.Session
	if _, err := c.send(ctx, method, "/pulls/"+sid+suffix, emptyBody(), "", &s, http.StatusOK); err != nil {
		return protocol.Session{}, err
	}
	if !validPull(s) || s.ID != sid || !slices.Contains(states, s.State) {
		return protocol.Session{}, ErrProtocol
	}
	return s, nil
}

func (c *Client) GetPull(ctx context.Context, sid string) (protocol.Session, error) {
	return c.pullSession(ctx, http.MethodGet, sid, "", "RESERVED", "ABORTED", "EXPIRED")
}

func (c *Client) RenewPull(ctx context.Context, sid string) (protocol.Session, error) {
	return c.pullSession(ctx, http.MethodPost, sid, "/renew", "RESERVED")
}

func (c *Client) ClosePull(ctx context.Context, sid string) (protocol.Session, error) {
	return c.pullSession(ctx, http.MethodDelete, sid, "", "ABORTED")
}

// PullManifest reads one page. The server may stop before limit to stay
// within the budget for inline metadata, even when more objects follow.
func (c *Client) PullManifest(ctx context.Context, sid, cursor string, limit int) (protocol.ManifestPage, error) {
	if !validSessionID(sid) || limit < 0 || limit > protocol.MaxListLimit {
		return protocol.ManifestPage{}, ErrArgument
	}
	if cursor != "" {
		if _, err := objectfmt.ParseID(cursor); err != nil {
			return protocol.ManifestPage{}, ErrArgument
		}
	}
	path, limit := pagePath("/pulls/"+sid+"/manifest", cursor, limit)
	var page protocol.ManifestPage
	if _, err := c.send(ctx, http.MethodGet, path, emptyBody(), "", &page, http.StatusOK); err != nil {
		return protocol.ManifestPage{}, err
	}
	if len(page.Objects) > limit {
		return protocol.ManifestPage{}, ErrProtocol
	}
	remaining := objectfmt.MaxPayloadBytes
	for _, d := range page.Objects {
		next := d.ID.String()
		if next <= cursor || len(d.Payload) > remaining || !validDescriptor(d) {
			return protocol.ManifestPage{}, ErrProtocol
		}
		remaining -= len(d.Payload)
		cursor = next
	}
	if page.NextCursor != nil && (len(page.Objects) == 0 || *page.NextCursor != cursor) {
		return protocol.ManifestPage{}, ErrProtocol
	}
	return page, nil
}

// Check individual metadata objects here. References and reachability need
// the entire snapshot and are checked by the caller across pages.
func validDescriptor(d protocol.Descriptor) bool {
	if d.Kind == objectfmt.Block {
		return d.Payload == nil && d.Size > 0 && d.Size <= objectfmt.MaxBlockBytes
	}
	if d.Payload == nil || int64(len(d.Payload)) != d.Size {
		return false
	}
	id, err := objectfmt.PayloadID(d.Kind, d.Payload)
	if err != nil || id != d.ID {
		return false
	}
	switch d.Kind {
	case objectfmt.File:
		_, err = objectfmt.DecodeFile(d.Payload)
	case objectfmt.Tree:
		_, err = objectfmt.DecodeTree(d.Payload)
	case objectfmt.Commit:
		_, err = objectfmt.DecodeCommit(d.Payload)
	default:
		return false
	}
	return err == nil
}

// Download opens one Block stream. A server that ignores Range returns the
// complete Block, so always write at the returned start. The caller must close
// the body and verify the digest of the assembled Block before using it.
func (c *Client) Download(ctx context.Context, sid string, id objectfmt.ID, size, offset int64) (io.ReadCloser, int64, error) {
	if !validSessionID(sid) || size < 1 || size > objectfmt.MaxBlockBytes || offset < 0 || offset > size {
		return nil, 0, ErrArgument
	}
	ctx, cancel := context.WithTimeout(ctx, exchangeTimeout)
	path := "/pulls/" + sid + "/objects/" + id.String()
	req, err := c.newRequest(ctx, http.MethodGet, path, emptyBody(), "", "application/octet-stream")
	if err != nil {
		cancel()
		return nil, 0, err
	}
	if offset > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(offset, 10)+"-")
	}
	res, err := c.roundTrip(req, http.StatusOK, http.StatusPartialContent)
	if err != nil {
		cancel()
		return nil, 0, err
	}
	start, ok := downloadStart(res, id, size, offset)
	if !ok {
		cancel()
		res.Body.Close()
		return nil, 0, ErrProtocol
	}
	return &downloadBody{body: res.Body, ctx: ctx, cancel: cancel, remaining: size - start}, start, nil
}

func downloadStart(res *http.Response, id objectfmt.ID, size, offset int64) (int64, bool) {
	h := res.Header
	if len(h.Values("Content-Type")) != 1 || !strings.EqualFold(h.Get("Content-Type"), "application/octet-stream") ||
		len(h.Values("ETag")) != 1 || h.Get("ETag") != strconv.Quote(id.String()) ||
		len(h.Values("Content-Encoding")) != 0 || res.Uncompressed || len(res.TransferEncoding) != 0 {
		return 0, false
	}
	var start int64
	ranges := h.Values("Content-Range")
	if res.StatusCode == http.StatusPartialContent {
		if offset == 0 || offset >= size || len(ranges) != 1 || ranges[0] != fmt.Sprintf("bytes %d-%d/%d", offset, size-1, size) {
			return 0, false
		}
		start = offset
	} else if len(ranges) != 0 {
		return 0, false
	}
	return start, res.ContentLength == size-start && len(h.Values("Content-Length")) == 1 && h.Get("Content-Length") == strconv.FormatInt(size-start, 10)
}

// Keep cancellation and the per-exchange deadline active while the caller
// consumes the response. Never turn a truncated body into a successful EOF.
type downloadBody struct {
	body      io.ReadCloser
	ctx       context.Context
	cancel    context.CancelFunc
	remaining int64
}

func (b *downloadBody) Read(p []byte) (int, error) {
	if b.remaining == 0 {
		return 0, io.EOF
	}
	if err := b.ctx.Err(); err != nil {
		return 0, errors.Join(ErrUnavailable, err)
	}
	n, err := b.body.Read(p[:min(int64(len(p)), b.remaining)])
	b.remaining -= int64(n)
	if err == io.EOF && b.remaining > 0 || err == io.ErrUnexpectedEOF {
		return n, errors.Join(ErrUnavailable, b.ctx.Err(), io.ErrUnexpectedEOF)
	}
	if err != nil && err != io.EOF {
		return n, errors.Join(ErrUnavailable, b.ctx.Err())
	}
	return n, err
}

func (b *downloadBody) Close() error {
	b.cancel()
	return b.body.Close()
}
