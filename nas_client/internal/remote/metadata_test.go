package remote

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"rag.local/client/internal/protocol"
)

const (
	repoID     = "0123456789abcdef0123456789abcdef"
	nextID     = "1123456789abcdef0123456789abcdef"
	commit     = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	repoJSON   = `{"id":"` + repoID + `","name":"Data","owner":"alice","head":null}`
	nextJSON   = `{"id":"` + nextID + `","name":"data","owner":"alice","head":"` + commit + `"}`
	quotaJSON  = `{"limit_bytes":9007199254740993,"used_bytes":1,"reserved_bytes":2,"available_bytes":9007199254740990,"max_objects":null,"used_objects":1,"reserved_objects":2}`
	impactJSON = `{"action":"repo.delete","user":"alice","repo":"Data","repositories":1,"snapshots":4,"active_sessions":2,"leases":3,"dry_run":false}`
	capsJSON   = `{
		"protocol_version":1,"object_format_version":1,"transfers_enabled":false,
		"max_request_body_bytes":4096,"max_manifest_part_bytes":8388608,"max_manifest_descriptors":8192,
		"max_manifest_parts":4096,"max_block_bytes":4194304,"max_snapshot_objects":1048576,
		"max_staged_bytes":268435456,"max_sessions":16,"lease_seconds":1800,"max_metadata_object_bytes":4194304,
		"default_list_limit":100,"max_list_limit":256,"chunking":{"profile":"fastcdc-rag-v1",
		"whole_file_bytes":262144,"min_bytes":262144,"target_bytes":1048576,"max_bytes":4194304}}`
)

type exchangeStep struct {
	request, body string
	status        int
	reply         string
}

// Check the whole ordered transcript so a hidden capabilities preflight,
// pagination request or retry is visible even if it ultimately succeeds.
func transcript(t *testing.T, lang string, steps ...exchangeStep) *Client {
	t.Helper()
	var count atomic.Int32
	t.Cleanup(func() {
		if int(count.Load()) != len(steps) {
			t.Errorf("expected %d requests, received %d", len(steps), count.Load())
		}
	})
	return tlsClient(t, lang, func(w http.ResponseWriter, r *http.Request) {
		i := int(count.Add(1)) - 1
		if i >= len(steps) {
			t.Error("unexpected extra request")
			w.WriteHeader(403)
			return
		}
		step := steps[i]
		if got := r.Method + " " + r.RequestURI; got != step.request {
			t.Errorf("got %s, want %s", got, step.request)
		}
		data, err := io.ReadAll(r.Body)
		if err != nil || string(data) != step.body || (step.body != "") != (r.Header.Get("Content-Type") == "application/json") {
			t.Errorf("unexpected body for %s: %q (%v)", step.request, data, err)
		}
		if step.status == 201 {
			w.Header().Set("Location", "/api/v1/repos/"+repoID)
		}
		w.WriteHeader(step.status)
		io.WriteString(w, step.reply)
	})
}

func TestMetadataOnly(t *testing.T) {
	c := transcript(t, "zh-Hant",
		exchangeStep{"GET /api/v1/capabilities", "", 200, capsJSON},
		exchangeStep{"GET /api/v1/me/quota", "", 200, quotaJSON},
		exchangeStep{"POST /api/v1/repos", `{"name":"Data"}`, 201, repoJSON},
		exchangeStep{"GET /api/v1/repos", "", 200, `{"repos":[],"next_cursor":null}`},
		exchangeStep{"GET /api/v1/repos?limit=1", "", 200, `{"repos":[` + repoJSON + `],"next_cursor":"` + repoID + `"}`},
		exchangeStep{"GET /api/v1/repos?cursor=" + repoID + "&limit=256", "", 200, `{"repos":[` + nextJSON + `],"next_cursor":null}`},
		exchangeStep{"GET /api/v1/repos/" + nextID, "", 200, nextJSON},
		exchangeStep{"GET /api/v1/repos/" + nextID + "/head", "", 200, `{"head":"` + commit + `"}`},
		exchangeStep{"GET /api/v1/repos/" + repoID + "/head", "", 200, `{"head":null}`},
		exchangeStep{"DELETE /api/v1/repos/" + repoID, "", 200, impactJSON},
	)
	ctx := context.Background()
	if caps, err := c.Capabilities(ctx); err != nil || caps.TransfersEnabled || caps.Chunking.Profile != "fastcdc-rag-v1" || caps.MaxManifestDescriptors != 8192 {
		t.Fatalf("capabilities: %+v, %v", caps, err)
	}
	if q, err := c.Quota(ctx); err != nil || q.LimitBytes != 9007199254740993 || q.MaxObjects != nil || q.ReservedObjects != 2 {
		t.Fatalf("quota: %+v, %v", q, err)
	}
	if r, err := c.CreateRepo(ctx, "Data"); err != nil || r.ID != repoID || r.Owner != "alice" || r.Head != nil {
		t.Fatalf("create: %+v, %v", r, err)
	}
	if p, err := c.ListRepos(ctx, "", 0); err != nil || p.Repos == nil || len(p.Repos) != 0 || p.NextCursor != nil {
		t.Fatalf("empty list: %+v, %v", p, err)
	}
	p, err := c.ListRepos(ctx, "", 1)
	if err != nil || len(p.Repos) != 1 || p.NextCursor == nil || *p.NextCursor != repoID {
		t.Fatalf("first page: %+v, %v", p, err)
	}
	p, err = c.ListRepos(ctx, *p.NextCursor, 256)
	if err != nil || len(p.Repos) != 1 || p.NextCursor != nil || p.Repos[0].ID != nextID {
		t.Fatalf("second page: %+v, %v", p, err)
	}
	if r, err := c.GetRepo(ctx, nextID); err != nil || r.Head == nil || r.Head.String() != commit {
		t.Fatalf("repository: %+v, %v", r, err)
	}
	if h, err := c.RepoHead(ctx, nextID); err != nil || h.Head == nil || h.Head.String() != commit {
		t.Fatalf("head: %+v, %v", h, err)
	}
	if h, err := c.RepoHead(ctx, repoID); err != nil || h.Head != nil {
		t.Fatalf("empty head: %+v, %v", h, err)
	}
	if impact, err := c.DeleteRepo(ctx, repoID); err != nil || impact.Repo != "Data" || impact.Sessions != 2 || impact.Leases != 3 || impact.Snapshots != 4 {
		t.Fatalf("delete: %+v, %v", impact, err)
	}
}

func TestLanguageOnly(t *testing.T) {
	c := transcript(t, "",
		exchangeStep{"GET /api/v1/me/language", "", 200, `{"language":null}`},
		exchangeStep{"PUT /api/v1/me/language", `{"language":"zh-Hans"}`, 200, `{"language":"zh-Hans"}`},
		exchangeStep{"GET /api/v1/me/language", "", 200, `{"language":"zh-Hans"}`},
		exchangeStep{"PUT /api/v1/me/language", `{"language":null}`, 200, `{"language":null}`},
	)
	ctx := context.Background()
	if got, err := c.Language(ctx); err != nil || got.Language != nil {
		t.Fatal("get unset preference", err)
	}
	lang := "zh-Hans"
	if got, err := c.SetLanguage(ctx, &lang); err != nil || got.Language == nil || *got.Language != lang {
		t.Fatal("set preference", err)
	}
	if got, err := c.Language(ctx); err != nil || got.Language == nil || *got.Language != lang {
		t.Fatal("get preference", err)
	}
	if got, err := c.SetLanguage(ctx, nil); err != nil || got.Language != nil {
		t.Fatal("clear preference", err)
	}
}

func TestCapabilitiesCompatibility(t *testing.T) {
	for _, tc := range []struct {
		from, to string
		want     error
	}{
		{`"protocol_version":1`, `"protocol_version":2`, ErrIncompatible},
		{`"object_format_version":1`, `"object_format_version":2`, ErrIncompatible},
		{`fastcdc-rag-v1`, `unknown`, ErrIncompatible},
		{`"whole_file_bytes":262144`, `"whole_file_bytes":1`, ErrIncompatible},
		{`"min_bytes":262144`, `"min_bytes":1`, ErrIncompatible},
		{`"target_bytes":1048576`, `"target_bytes":1`, ErrIncompatible},
		{`"max_bytes":4194304`, `"max_bytes":1`, ErrIncompatible},
		{`"min_bytes":262144,`, ``, ErrProtocol},
		{`"transfers_enabled":false,`, ``, ErrProtocol},
		{`"max_list_limit":256`, `"max_list_limit":0`, ErrProtocol},
	} {
		t.Run(tc.from, func(t *testing.T) {
			c := transcript(t, "", exchangeStep{"GET /api/v1/capabilities", "", 200, strings.Replace(capsJSON, tc.from, tc.to, 1)})
			if _, err := c.Capabilities(context.Background()); !errors.Is(err, tc.want) {
				t.Errorf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestRejectInconsistentMetadata(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, operation, reply string
	}{
		{"missing max objects", "quota", strings.Replace(quotaJSON, `"max_objects":null,`, "", 1)},
		{"wrong available bytes", "quota", strings.Replace(quotaJSON, `9007199254740990`, "0", 1)},
		{"missing language", "get language", `{}`},
		{"unknown language", "get language", `{"language":"fr"}`},
		{"set mismatch", "set language", `{"language":null}`},
		{"missing head", "head", `{}`},
		{"bad commit", "head", `{"head":"` + strings.ToUpper(commit) + `"}`},
		{"missing repo head", "get", strings.Replace(repoJSON, `,"head":null`, "", 1)},
		{"wrong ID", "get", nextJSON},
		{"bad owner", "get", strings.Replace(repoJSON, `alice`, "../alice", 1)},
		{"wrong name", "create", strings.Replace(repoJSON, `Data`, "data", 1)},
		{"location mismatch", "create", strings.Replace(repoJSON, repoID, nextID, 1)},
		{"delete preview", "delete", strings.Replace(impactJSON, "false", "true", 1)},
		{"missing count", "delete", strings.Replace(impactJSON, `"leases":3,`, "", 1)},
		{"null array", "list", `{"repos":null,"next_cursor":null}`},
		{"missing cursor", "list", `{"repos":[]}`},
		{"empty continuation", "list", `{"repos":[],"next_cursor":"` + repoID + `"}`},
		{"wrong cursor", "list", `{"repos":[` + repoJSON + `],"next_cursor":"` + nextID + `"}`},
		{"cursor loop", "after", `{"repos":[` + repoJSON + `],"next_cursor":"` + repoID + `"}`},
		{"unsorted", "list", `{"repos":[` + nextJSON + `,` + repoJSON + `],"next_cursor":null}`},
		{"different owners", "list", `{"repos":[` + repoJSON + `,` + strings.Replace(nextJSON, "alice", "bob", 1) + `],"next_cursor":null}`},
		{"missing nested head", "list", `{"repos":[` + strings.Replace(repoJSON, `,"head":null`, "", 1) + `],"next_cursor":null}`},
		{"more than requested", "limited", `{"repos":[` + repoJSON + `,` + nextJSON + `],"next_cursor":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tlsClient(t, "", func(w http.ResponseWriter, r *http.Request) {
				if tc.operation == "create" {
					w.Header().Set("Location", "/api/v1/repos/"+repoID)
					w.WriteHeader(201)
				}
				io.WriteString(w, tc.reply)
			})
			var err error
			switch tc.operation {
			case "quota":
				_, err = c.Quota(ctx)
			case "get language":
				_, err = c.Language(ctx)
			case "set language":
				lang := "en"
				_, err = c.SetLanguage(ctx, &lang)
			case "head":
				_, err = c.RepoHead(ctx, repoID)
			case "get":
				_, err = c.GetRepo(ctx, repoID)
			case "create":
				_, err = c.CreateRepo(ctx, "Data")
			case "delete":
				_, err = c.DeleteRepo(ctx, repoID)
			case "list":
				_, err = c.ListRepos(ctx, "", 0)
			case "after":
				_, err = c.ListRepos(ctx, repoID, 1)
			case "limited":
				_, err = c.ListRepos(ctx, "", 1)
			}
			if !errors.Is(err, ErrProtocol) {
				t.Errorf("got %v", err)
			}
		})
	}
}

func TestNotFound(t *testing.T) {
	c := transcript(t, "", exchangeStep{"GET /api/v1/repos/" + repoID, "", 404, `{"code":"not_found","message":"unavailable","retryable":false,"details":null}`})
	_, err := c.GetRepo(context.Background(), repoID)
	var api *protocol.APIError
	if !errors.As(err, &api) || api.Status != 404 || api.Code != "not_found" || string(api.Details) != "null" {
		t.Errorf("not found: %v", err)
	}
}
