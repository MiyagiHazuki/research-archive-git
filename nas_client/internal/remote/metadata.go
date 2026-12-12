package remote

import (
	"context"
	"net/http"
	"net/url"
	"strconv"

	"rag.local/client/internal/protocol"
	"rag.local/nas/pkg/chunking"
	"rag.local/nas/pkg/objectfmt"
)

// Capabilities checks the v1 wire format even on a metadata-only daemon.
func (c *Client) Capabilities(ctx context.Context) (protocol.Capabilities, error) {
	var caps protocol.Capabilities
	if _, err := c.exchange(ctx, http.MethodGet, "/capabilities", nil, http.StatusOK, &caps); err != nil {
		return protocol.Capabilities{}, err
	}
	profile := protocol.Chunking{
		Profile: chunking.Profile, WholeFileBytes: chunking.WholeFileBytes,
		MinBytes: chunking.MinBytes, TargetBytes: chunking.TargetBytes, MaxBytes: chunking.MaxBytes,
	}
	if caps.ProtocolVersion != 1 || caps.ObjectFormatVersion != objectfmt.FormatVersion || caps.Chunking != profile ||
		caps.MaxBlockBytes != objectfmt.MaxBlockBytes || caps.MaxMetadataObjectBytes != objectfmt.MaxPayloadBytes {
		return protocol.Capabilities{}, ErrIncompatible
	}
	if caps.MaxRequestBodyBytes <= 0 || caps.MaxManifestPartBytes <= 0 || caps.MaxManifestDescriptors <= 0 ||
		caps.MaxManifestParts <= 0 || caps.MaxSnapshotObjects <= 0 || caps.MaxStagedBytes <= 0 ||
		caps.MaxSessions <= 0 || caps.LeaseSeconds <= 0 || caps.DefaultListLimit <= 0 ||
		caps.DefaultListLimit > caps.MaxListLimit || caps.MaxListLimit > protocol.MaxListLimit {
		return protocol.Capabilities{}, ErrProtocol
	}
	return caps, nil
}

func (c *Client) Quota(ctx context.Context) (protocol.Quota, error) {
	var q protocol.Quota
	if _, err := c.exchange(ctx, http.MethodGet, "/me/quota", nil, http.StatusOK, &q); err != nil {
		return protocol.Quota{}, err
	}
	// Compare by subtraction so untrusted counts cannot overflow a sum.
	if q.LimitBytes <= 0 || q.UsedBytes < 0 || q.ReservedBytes < 0 || q.UsedBytes > q.LimitBytes ||
		q.AvailableBytes < 0 || q.AvailableBytes != q.LimitBytes-q.UsedBytes-q.ReservedBytes ||
		q.UsedObjects < 0 || q.ReservedObjects < 0 ||
		q.MaxObjects != nil && (*q.MaxObjects <= 0 || q.UsedObjects > *q.MaxObjects-q.ReservedObjects) {
		return protocol.Quota{}, ErrProtocol
	}
	return q, nil
}

func validLanguage(lang string) bool {
	return lang == "en" || lang == "zh-Hans" || lang == "zh-Hant"
}

func (c *Client) Language(ctx context.Context) (protocol.Language, error) {
	var result protocol.Language
	if _, err := c.exchange(ctx, http.MethodGet, "/me/language", nil, http.StatusOK, &result); err != nil {
		return protocol.Language{}, err
	}
	if result.Language != nil && !validLanguage(*result.Language) {
		return protocol.Language{}, ErrProtocol
	}
	return result, nil
}

// SetLanguage accepts a canonical display tag or nil to clear the preference.
func (c *Client) SetLanguage(ctx context.Context, lang *string) (protocol.Language, error) {
	if lang != nil && !validLanguage(*lang) {
		return protocol.Language{}, ErrArgument
	}
	var result protocol.Language
	input := protocol.Language{Language: lang}
	if _, err := c.exchange(ctx, http.MethodPut, "/me/language", input, http.StatusOK, &result); err != nil {
		return protocol.Language{}, err
	}
	if (lang == nil) != (result.Language == nil) || lang != nil && *lang != *result.Language {
		return protocol.Language{}, ErrProtocol
	}
	return result, nil
}

func validRepo(repo protocol.Repo) bool {
	return protocol.ValidRepoID(repo.ID) && protocol.ValidName(repo.Name) && protocol.ValidName(repo.Owner)
}

// pagePath encodes a validated cursor and limit, returning the effective
// limit even when the request leaves it to the server default.
func pagePath(path, cursor string, limit int) (string, int) {
	query := url.Values{}
	if cursor != "" {
		query.Set("cursor", cursor)
	}
	if limit != 0 {
		query.Set("limit", strconv.Itoa(limit))
	} else {
		limit = protocol.DefaultListLimit
	}
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	return path, limit
}

// ListRepos reads just one page, strictly after cursor. Zero requests the
// default limit; NextCursor, when present, must identify the final row.
func (c *Client) ListRepos(ctx context.Context, cursor string, limit int) (protocol.RepoList, error) {
	if cursor != "" && !protocol.ValidRepoID(cursor) || limit < 0 || limit > protocol.MaxListLimit {
		return protocol.RepoList{}, ErrArgument
	}
	path, limit := pagePath("/repos", cursor, limit)
	var page protocol.RepoList
	if _, err := c.exchange(ctx, http.MethodGet, path, nil, http.StatusOK, &page); err != nil {
		return protocol.RepoList{}, err
	}
	if len(page.Repos) > limit {
		return protocol.RepoList{}, ErrProtocol
	}
	names := make(map[string]bool, len(page.Repos))
	for _, repo := range page.Repos {
		if !validRepo(repo) || repo.ID <= cursor || repo.Owner != page.Repos[0].Owner || names[repo.Name] {
			return protocol.RepoList{}, ErrProtocol
		}
		names[repo.Name] = true
		cursor = repo.ID
	}
	if page.NextCursor != nil && (len(page.Repos) == 0 || *page.NextCursor != cursor) {
		return protocol.RepoList{}, ErrProtocol
	}
	return page, nil
}

func (c *Client) GetRepo(ctx context.Context, id string) (protocol.Repo, error) {
	if !protocol.ValidRepoID(id) {
		return protocol.Repo{}, ErrArgument
	}
	var repo protocol.Repo
	if _, err := c.exchange(ctx, http.MethodGet, "/repos/"+id, nil, http.StatusOK, &repo); err != nil {
		return protocol.Repo{}, err
	}
	if !validRepo(repo) || repo.ID != id {
		return protocol.Repo{}, ErrProtocol
	}
	return repo, nil
}

func (c *Client) RepoHead(ctx context.Context, id string) (protocol.Head, error) {
	if !protocol.ValidRepoID(id) {
		return protocol.Head{}, ErrArgument
	}
	var head protocol.Head
	if _, err := c.exchange(ctx, http.MethodGet, "/repos/"+id+"/head", nil, http.StatusOK, &head); err != nil {
		return protocol.Head{}, err
	}
	return head, nil
}

// CreateRepo has no idempotency key. If the response is lost, check the
// owner's repositories before deciding whether to submit another request.
func (c *Client) CreateRepo(ctx context.Context, name string) (protocol.Repo, error) {
	if !protocol.ValidName(name) {
		return protocol.Repo{}, ErrArgument
	}
	var repo protocol.Repo
	headers, err := c.exchange(ctx, http.MethodPost, "/repos", protocol.CreateRepo{Name: name}, http.StatusCreated, &repo)
	if err != nil {
		return protocol.Repo{}, err
	}
	location := headers.Values("Location")
	if !validRepo(repo) || repo.Name != name || repo.Head != nil || len(location) > 1 ||
		len(location) == 1 && location[0] != apiPrefix+"/repos/"+repo.ID {
		return protocol.Repo{}, ErrProtocol
	}
	return repo, nil
}

// DeleteRepo executes once, by ID. The caller owns confirmation and any
// reconciliation after an interrupted request.
func (c *Client) DeleteRepo(ctx context.Context, id string) (protocol.Impact, error) {
	if !protocol.ValidRepoID(id) {
		return protocol.Impact{}, ErrArgument
	}
	var impact protocol.Impact
	if _, err := c.exchange(ctx, http.MethodDelete, "/repos/"+id, nil, http.StatusOK, &impact); err != nil {
		return protocol.Impact{}, err
	}
	if impact.Action != "repo.delete" || impact.DryRun || impact.Repositories != 1 ||
		!protocol.ValidName(impact.User) || !protocol.ValidName(impact.Repo) || impact.Session != "" ||
		impact.Snapshots < 0 || impact.Sessions < 0 || impact.Leases < 0 {
		return protocol.Impact{}, ErrProtocol
	}
	return impact, nil
}
