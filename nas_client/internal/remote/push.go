package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"unicode/utf8"

	"rag.local/client/internal/protocol"
	"rag.local/nas/pkg/objectfmt"
)

const (
	maxManifestPartBytes   = 8 << 20
	maxManifestDescriptors = 8192
	maxManifestParts       = 4096
)

var idempotencyKey = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

// The store issues both session and repository IDs as 16 random bytes in
// lowercase hex. Validate the spelling before using an opaque ID in a path.
func validSessionID(sid string) bool { return protocol.ValidRepoID(sid) }

func validPush(s protocol.Session, sid string) bool {
	if !validSessionID(s.ID) || sid != "" && s.ID != sid || !protocol.ValidRepoID(s.RepoID) ||
		s.Operation != "push" || s.CreatedNS <= 0 || s.ExpiresNS <= s.CreatedNS {
		return false
	}
	switch s.State {
	case "CREATED", "RESERVED", "UPLOADING", "VERIFYING", "ABORTED", "EXPIRED":
		return s.Result == nil && s.Failure == nil
	case "COMMITTED":
		return s.Result != nil && *s.Result == s.Target && s.Failure == nil
	case "FAILED":
		return s.Result == nil && s.Failure != nil && *s.Failure != ""
	default:
		return false
	}
}

// CreatePush can return a later state on replay of the same key and request.
func (c *Client) CreatePush(ctx context.Context, repo string, in protocol.CreatePush) (protocol.Session, error) {
	if !protocol.ValidRepoID(repo) || !idempotencyKey.MatchString(in.IdempotencyKey) {
		return protocol.Session{}, ErrArgument
	}
	var s protocol.Session
	headers, err := c.exchange(ctx, http.MethodPost, "/repos/"+repo+"/pushes", in, http.StatusCreated, &s)
	if err != nil {
		return protocol.Session{}, err
	}
	location := headers.Values("Location")
	if !validPush(s, "") || s.RepoID != repo || s.Target != in.Target ||
		(s.BaseHead == nil) != (in.BaseHead == nil) || s.BaseHead != nil && *s.BaseHead != *in.BaseHead ||
		len(location) > 1 || len(location) == 1 && location[0] != apiPrefix+"/pushes/"+s.ID {
		return protocol.Session{}, ErrProtocol
	}
	return s, nil
}

func (c *Client) pushSession(ctx context.Context, method, sid, suffix string, states ...string) (protocol.Session, error) {
	if !validSessionID(sid) {
		return protocol.Session{}, ErrArgument
	}
	var s protocol.Session
	if _, err := c.send(ctx, method, "/pushes/"+sid+suffix, emptyBody(), "", &s, http.StatusOK); err != nil {
		return protocol.Session{}, err
	}
	if !validPush(s, sid) || len(states) != 0 && !slices.Contains(states, s.State) {
		return protocol.Session{}, ErrProtocol
	}
	return s, nil
}

func (c *Client) GetPush(ctx context.Context, sid string) (protocol.Session, error) {
	return c.pushSession(ctx, http.MethodGet, sid, "")
}

func (c *Client) RenewPush(ctx context.Context, sid string) (protocol.Session, error) {
	return c.pushSession(ctx, http.MethodPost, sid, "/renew", "CREATED", "RESERVED", "UPLOADING", "VERIFYING")
}

// AbortPush returns the actual terminal state, including a concurrent commit.
func (c *Client) AbortPush(ctx context.Context, sid string) (protocol.Session, error) {
	return c.pushSession(ctx, http.MethodDelete, sid, "", "ABORTED", "EXPIRED", "FAILED", "COMMITTED")
}

// Check the envelope and descriptor count without decoding object payloads.
// The snapshot builder owns descriptor contents and reference budgets.
func validManifestPart(raw []byte) bool {
	if len(raw) == 0 || len(raw) > maxManifestPartBytes || !utf8.Valid(raw) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := d.Token(); err != nil || tok != json.Delim('[') {
		return false
	}
	var descriptor json.RawMessage
	for count := 0; d.More(); count++ {
		if count >= maxManifestDescriptors || d.Decode(&descriptor) != nil || descriptor[0] != '{' {
			return false
		}
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim(']') {
		return false
	}
	_, err := d.Token()
	return err == io.EOF
}

func (c *Client) putRaw(ctx context.Context, path, media string, raw []byte, out any) error {
	// RoundTrip may still be reading the body when an early refusal arrives.
	// Keep the caller free to reuse its buffer as soon as this method returns.
	_, err := c.send(ctx, http.MethodPut, path, bytes.NewReader(bytes.Clone(raw)), media, out, http.StatusOK)
	return err
}

// StagePart sends the exact bytes covered by the manifest hash.
func (c *Client) StagePart(ctx context.Context, sid string, part int, raw []byte) error {
	if !validSessionID(sid) || part < 0 || part >= maxManifestParts || !validManifestPart(raw) {
		return ErrArgument
	}
	var reply struct {
		Part int `json:"part"`
	}
	path := "/pushes/" + sid + "/manifest/" + strconv.Itoa(part)
	if err := c.putRaw(ctx, path, "application/json", raw, &reply); err != nil {
		return err
	}
	if reply.Part != part {
		return ErrProtocol
	}
	return nil
}

func (c *Client) Reserve(ctx context.Context, sid string, in protocol.Seal) (protocol.Session, error) {
	if _, err := objectfmt.ParseID(in.ManifestHash); err != nil || !validSessionID(sid) || in.Parts < 1 || in.Parts > maxManifestParts {
		return protocol.Session{}, ErrArgument
	}
	var s protocol.Session
	if _, err := c.exchange(ctx, http.MethodPost, "/pushes/"+sid+"/reserve", in, http.StatusOK, &s); err != nil {
		return protocol.Session{}, err
	}
	// An identical seal may be replayed after the session has advanced.
	if !validPush(s, sid) || !slices.Contains([]string{"RESERVED", "UPLOADING", "VERIFYING", "COMMITTED"}, s.State) {
		return protocol.Session{}, ErrProtocol
	}
	return s, nil
}

// Missing reads one page strictly after cursor. A zero limit requests the
// server default; the caller controls pagination and any subsequent uploads.
func (c *Client) Missing(ctx context.Context, sid, cursor string, limit int) (protocol.MissingPage, error) {
	if !validSessionID(sid) || limit < 0 || limit > protocol.MaxListLimit {
		return protocol.MissingPage{}, ErrArgument
	}
	if cursor != "" {
		if _, err := objectfmt.ParseID(cursor); err != nil {
			return protocol.MissingPage{}, ErrArgument
		}
	}
	path, limit := pagePath("/pushes/"+sid+"/missing", cursor, limit)
	var page protocol.MissingPage
	if _, err := c.send(ctx, http.MethodGet, path, emptyBody(), "", &page, http.StatusOK); err != nil {
		return protocol.MissingPage{}, err
	}
	if len(page.Missing) > limit {
		return protocol.MissingPage{}, ErrProtocol
	}
	for _, id := range page.Missing {
		next := id.String()
		if next <= cursor {
			return protocol.MissingPage{}, ErrProtocol
		}
		cursor = next
	}
	if page.NextCursor != nil && (len(page.Missing) != limit || *page.NextCursor != cursor) {
		return protocol.MissingPage{}, ErrProtocol
	}
	return page, nil
}

// Upload sends one complete Block, never a JSON or base64 representation.
func (c *Client) Upload(ctx context.Context, sid string, id objectfmt.ID, raw []byte) error {
	if !validSessionID(sid) {
		return ErrArgument
	}
	if got, err := objectfmt.PayloadID(objectfmt.Block, raw); err != nil || got != id {
		return ErrArgument
	}
	var reply struct {
		ID objectfmt.ID `json:"id"`
	}
	if err := c.putRaw(ctx, "/pushes/"+sid+"/objects/"+id.String(), "application/octet-stream", raw, &reply); err != nil {
		return err
	}
	if reply.ID != id {
		return ErrProtocol
	}
	return nil
}

// Finalize returns VERIFYING without polling. Only a matching COMMITTED
// result completes the push.
func (c *Client) Finalize(ctx context.Context, sid string) (protocol.Session, error) {
	if !validSessionID(sid) {
		return protocol.Session{}, ErrArgument
	}
	var s protocol.Session
	res, err := c.send(ctx, http.MethodPost, "/pushes/"+sid+"/finalize", emptyBody(), "", &s, http.StatusOK, http.StatusAccepted)
	if err != nil {
		return protocol.Session{}, err
	}
	if !validPush(s, sid) || res.StatusCode == http.StatusOK && s.State != "COMMITTED" ||
		res.StatusCode == http.StatusAccepted && s.State != "VERIFYING" {
		return protocol.Session{}, ErrProtocol
	}
	return s, nil
}
