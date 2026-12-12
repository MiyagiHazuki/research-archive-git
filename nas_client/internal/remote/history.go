package remote

import (
	"context"
	"net/http"

	"rag.local/client/internal/protocol"
	"rag.local/nas/pkg/objectfmt"
)

// Check the immutable fields against the canonical Commit. Summary and
// retention are separate server-maintained information.
func validRecord(r protocol.CommitRecord) bool {
	if !protocol.ValidName(r.Author) || len(r.Summary) == 0 || r.Summary[0] != '{' {
		return false
	}
	obj := objectfmt.CommitData{Author: r.Author, Root: r.Root, Time: r.TimeNS, Message: r.Message}
	if r.Parent != nil {
		obj.Parents = []objectfmt.ID{*r.Parent}
	}
	id, err := obj.ID()
	return err == nil && id == r.ID
}

// History reads a newest-first page. Unlike manifest cursors, its cursor
// identifies the first row to return, not the last row already displayed.
func (c *Client) History(ctx context.Context, repo, cursor string, limit int) (protocol.CommitPage, error) {
	var page protocol.CommitPage
	if !protocol.ValidRepoID(repo) || limit < 0 || limit > protocol.MaxListLimit {
		return page, ErrArgument
	}
	if cursor != "" {
		if _, err := objectfmt.ParseID(cursor); err != nil {
			return page, ErrArgument
		}
	}
	path, n := pagePath("/repos/"+repo+"/commits", cursor, limit)
	if _, err := c.exchange(ctx, http.MethodGet, path, nil, http.StatusOK, &page); err != nil {
		return protocol.CommitPage{}, err
	}
	if !validPage(page, cursor, n) {
		return protocol.CommitPage{}, ErrProtocol
	}
	return page, nil
}

func validPage(page protocol.CommitPage, cursor string, limit int) bool {
	if len(page.Commits) == 0 {
		return cursor == "" && page.NextCursor == nil
	}
	if len(page.Commits) > limit || cursor != "" && page.Commits[0].ID.String() != cursor {
		return false
	}
	for i, item := range page.Commits {
		if !validRecord(item) || item.Author != page.Commits[0].Author {
			return false
		}
		next := page.NextCursor
		if i+1 < len(page.Commits) {
			next = &page.Commits[i+1].ID
		}
		if (item.Parent == nil) != (next == nil) || next != nil && *next != *item.Parent {
			return false
		}
	}
	return true
}

func (c *Client) Prune(ctx context.Context, repo string, commit objectfmt.ID) (protocol.CommitRecord, error) {
	var r protocol.CommitRecord
	if !protocol.ValidRepoID(repo) {
		return r, ErrArgument
	}
	path := "/repos/" + repo + "/commits/" + commit.String()
	if _, err := c.exchange(ctx, http.MethodDelete, path, nil, http.StatusOK, &r); err != nil {
		return protocol.CommitRecord{}, err
	}
	if r.ID != commit || r.Retained || !validRecord(r) {
		return protocol.CommitRecord{}, ErrProtocol
	}
	return r, nil
}

func (c *Client) Restore(ctx context.Context, repo string, req protocol.RestoreRequest) (protocol.Session, error) {
	var s protocol.Session
	if !protocol.ValidRepoID(repo) || !idempotencyKey.MatchString(req.IdempotencyKey) {
		return s, ErrArgument
	}
	if _, err := c.exchange(ctx, http.MethodPost, "/repos/"+repo+"/restore", req, http.StatusOK, &s); err != nil {
		return protocol.Session{}, err
	}
	if !validSessionID(s.ID) || s.Operation != "restore" || s.RepoID != repo || s.State != "COMMITTED" || s.Failure != nil || s.Result == nil || *s.Result != s.Target || s.Target == req.Commit ||
		(s.BaseHead == nil) != (req.BaseHead == nil) || s.BaseHead != nil && *s.BaseHead != *req.BaseHead || s.CreatedNS <= 0 || s.ExpiresNS <= s.CreatedNS {
		return protocol.Session{}, ErrProtocol
	}
	return s, nil
}
