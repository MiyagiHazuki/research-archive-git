package remote

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"rag.local/client/internal/protocol"
	"rag.local/nas/pkg/objectfmt"
)

const (
	pushID   = nextID
	pushPath = "/api/v1/pushes/" + pushID
	previous = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	created  = `{"id":"` + pushID + `","repo_id":"` + repoID + `","operation":"push","base_head":null,"target":"` + commit + `","state":"CREATED","created_ns":9007199254740993,"expires_ns":9007199254740994,"result":null,"failure":null}`
)

func pushReply(state string) string {
	s := strings.Replace(created, "CREATED", state, 1)
	switch state {
	case "COMMITTED":
		return strings.Replace(s, `"result":null`, `"result":"`+commit+`"`, 1)
	case "FAILED":
		return strings.Replace(s, `"failure":null`, `"failure":"head_conflict"`, 1)
	}
	return s
}

func TestCreatePushAndReplay(t *testing.T) {
	base, _ := objectfmt.ParseID(previous)
	target, _ := objectfmt.ParseID(commit)
	in := protocol.CreatePush{BaseHead: &base, Target: target, IdempotencyKey: "Key_1.0-replay"}
	var calls atomic.Int32
	c := tlsClient(t, "en", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != "POST" || r.RequestURI != "/api/v1/repos/"+repoID+"/pushes" || r.Header.Get("Content-Type") != "application/json" ||
			string(body) != `{"base_head":"`+previous+`","target":"`+commit+`","idempotency_key":"Key_1.0-replay"}` {
			t.Errorf("unexpected creation: %s %s %s (%v)", r.Method, r.RequestURI, body, err)
		}
		state := "CREATED"
		if calls.Add(1) == 2 {
			state = "COMMITTED"
		}
		w.Header().Set("Location", pushPath)
		w.WriteHeader(201)
		io.WriteString(w, strings.Replace(pushReply(state), `"base_head":null`, `"base_head":"`+previous+`"`, 1))
	})
	for i, state := range []string{"CREATED", "COMMITTED"} {
		s, err := c.CreatePush(context.Background(), repoID, in)
		if err != nil || s.ID != pushID || s.BaseHead == nil || *s.BaseHead != base || s.Target != target || s.State != state || int(calls.Load()) != i+1 {
			t.Fatalf("create: %+v, %v", s, err)
		}
	}
}

func TestPushExchanges(t *testing.T) {
	// Whitespace is part of the seal. This body also exceeds the control request cap.
	part := "\n[" + strings.Repeat(" ", 4096) + `{"size":1, "kind":1,"id":"` + previous + `"}]` + "\r\n"
	c := transcript(t, "zh-Hant",
		exchangeStep{"GET " + pushPath, "", 200, created},
		exchangeStep{"POST " + pushPath + "/renew", "", 200, created},
		exchangeStep{"PUT " + pushPath + "/manifest/0", part, 200, `{"part":0}`},
		exchangeStep{"POST " + pushPath + "/reserve", `{"parts":1,"manifest_hash":"` + commit + `"}`, 200, pushReply("RESERVED")},
		exchangeStep{"GET " + pushPath + "/missing?limit=1", "", 200, `{"missing":["` + previous + `"],"next_cursor":"` + previous + `"}`},
		exchangeStep{"GET " + pushPath + "/missing?cursor=" + previous + "&limit=256", "", 200, `{"missing":["` + commit + `"],"next_cursor":null}`},
		exchangeStep{"GET " + pushPath + "/missing", "", 200, `{"missing":[],"next_cursor":null}`},
		exchangeStep{"POST " + pushPath + "/finalize", "", 202, pushReply("VERIFYING")},
		exchangeStep{"GET " + pushPath, "", 200, pushReply("UPLOADING")},
		exchangeStep{"POST " + pushPath + "/finalize", "", 200, pushReply("COMMITTED")},
		exchangeStep{"DELETE " + pushPath, "", 200, pushReply("COMMITTED")},
	)
	ctx := context.Background()
	if s, err := c.GetPush(ctx, pushID); err != nil || s.CreatedNS != 9007199254740993 || s.BaseHead != nil || s.State != "CREATED" {
		t.Fatalf("get: %+v, %v", s, err)
	}
	if s, err := c.RenewPush(ctx, pushID); err != nil || s.ExpiresNS != 9007199254740994 {
		t.Fatalf("renew: %+v, %v", s, err)
	}
	if err := c.StagePart(ctx, pushID, 0, []byte(part)); err != nil {
		t.Fatal(err)
	}
	if s, err := c.Reserve(ctx, pushID, protocol.Seal{Parts: 1, ManifestHash: commit}); err != nil || s.State != "RESERVED" {
		t.Fatalf("reserve: %+v, %v", s, err)
	}
	first, err := c.Missing(ctx, pushID, "", 1)
	if err != nil || len(first.Missing) != 1 || first.Missing[0].String() != previous || first.NextCursor == nil || *first.NextCursor != previous {
		t.Fatalf("first: %+v, %v", first, err)
	}
	if p, err := c.Missing(ctx, pushID, *first.NextCursor, 256); err != nil || len(p.Missing) != 1 || p.Missing[0].String() != commit || p.NextCursor != nil {
		t.Fatalf("last: %+v, %v", p, err)
	}
	if p, err := c.Missing(ctx, pushID, "", 0); err != nil || p.Missing == nil || len(p.Missing) != 0 || p.NextCursor != nil {
		t.Fatalf("empty: %+v, %v", p, err)
	}
	if s, err := c.Finalize(ctx, pushID); err != nil || s.State != "VERIFYING" || s.Result != nil {
		t.Fatalf("pending: %+v, %v", s, err)
	}
	if s, err := c.GetPush(ctx, pushID); err != nil || s.State != "UPLOADING" {
		t.Fatalf("get: %+v, %v", s, err)
	}
	if s, err := c.Finalize(ctx, pushID); err != nil || s.Result == nil || s.Result.String() != commit {
		t.Fatalf("commit: %+v, %v", s, err)
	}
	if s, err := c.AbortPush(ctx, pushID); err != nil || s.State != "COMMITTED" {
		t.Fatalf("abort after commit: %+v, %v", s, err)
	}
}

func TestUploadBlock(t *testing.T) {
	raw := bytes.Repeat([]byte{0, '\n', 0xff, 0x80}, 2048)
	id, err := objectfmt.PayloadID(objectfmt.Block, raw)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	c := tlsClient(t, "en", func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if r.Method != "PUT" || r.RequestURI != pushPath+"/objects/"+id.String() || r.Header.Get("Content-Type") != "application/octet-stream" ||
			r.ContentLength != int64(len(raw)) || !bytes.Equal(data, raw) || err != nil {
			t.Errorf("unexpected block: %s %s (%d bytes, %v)", r.Method, r.RequestURI, len(data), err)
		}
		switch calls.Add(1) {
		case 1:
			io.WriteString(w, `{"id":"`+id.String()+`"}`)
		case 2:
			io.WriteString(w, `{"id":"`+commit+`"}`)
		case 3:
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(409)
			io.WriteString(w, `{"code":"busy","message":"upload busy","retryable":true,"details":null}`)
		default:
			t.Error("unexpected retry")
		}
	})
	ctx := context.Background()
	if err := c.Upload(ctx, pushID, id, raw); err != nil {
		t.Fatal(err)
	}
	if err := c.Upload(ctx, pushID, id, raw); !errors.Is(err, ErrProtocol) {
		t.Errorf("wrong echo: %v", err)
	}
	var api *protocol.APIError
	if err := c.Upload(ctx, pushID, id, raw); !errors.As(err, &api) || !api.Retryable || api.Code != "busy" || api.Status != 409 || api.RetryAfter != "2" || calls.Load() != 3 {
		t.Fatalf("upload refusal: %v, calls=%d", err, calls.Load())
	}
}

func TestPushArguments(t *testing.T) {
	c := tlsClient(t, "", func(http.ResponseWriter, *http.Request) { t.Error("bad input reached server") })
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if !errors.Is(err, ErrArgument) {
			t.Errorf("want ErrArgument, got %v", err)
		}
	}
	for _, key := range []string{"", "bad/key", strings.Repeat("x", 129)} {
		_, err := c.CreatePush(ctx, repoID, protocol.CreatePush{IdempotencyKey: key})
		check(err)
	}
	for _, sid := range []string{"", "../", strings.ToUpper(pushID), pushID + "a"} {
		_, err := c.GetPush(ctx, sid)
		check(err)
	}
	for _, in := range []protocol.Seal{{Parts: 0, ManifestHash: commit}, {Parts: 4097, ManifestHash: commit}, {Parts: 1, ManifestHash: strings.ToUpper(commit)}} {
		_, err := c.Reserve(ctx, pushID, in)
		check(err)
	}
	_, err := c.Missing(ctx, pushID, "?x=1", 1)
	check(err)
	for _, limit := range []int{-1, 257} {
		_, err := c.Missing(ctx, pushID, "", limit)
		check(err)
	}
	check(c.StagePart(ctx, pushID, -1, []byte(`[]`)))
	check(c.StagePart(ctx, pushID, 4096, []byte(`[]`)))
	for _, raw := range [][]byte{nil, []byte(`{}`), []byte(`[null]`), []byte(`[] []`), []byte(`[` + strings.Repeat(`{},`, 8192) + `{}]`), make([]byte, (8<<20)+1)} {
		check(c.StagePart(ctx, pushID, 0, raw))
	}
	check(c.Upload(ctx, pushID, objectfmt.ID{}, nil))
	check(c.Upload(ctx, pushID, objectfmt.ID{}, make([]byte, objectfmt.MaxBlockBytes+1)))
	check(c.Upload(ctx, pushID, objectfmt.ID{}, []byte("wrong digest")))
}

func TestRejectPushReplies(t *testing.T) {
	ctx := context.Background()
	target, _ := objectfmt.ParseID(commit)
	for _, tc := range []struct {
		name, op string
		status   int
		body     string
	}{
		{"get wrong session", "get", 200, strings.Replace(created, pushID, repoID, 1)},
		{"bad repo", "get", 200, strings.Replace(created, repoID, "bad", 1)},
		{"operation", "get", 200, strings.Replace(created, "push", "pull", 1)},
		{"unknown state", "get", 200, pushReply("DONE")},
		{"missing failure", "get", 200, strings.Replace(created, `,"failure":null`, "", 1)},
		{"missing result", "get", 200, strings.Replace(created, `,"result":null`, "", 1)},
		{"missing base", "get", 200, strings.Replace(created, `,"base_head":null`, "", 1)},
		{"bad base", "get", 200, strings.Replace(created, `"base_head":null`, `"base_head":"bad"`, 1)},
		{"null target", "get", 200, strings.Replace(created, `"`+commit+`"`, "null", 1)},
		{"bad lease", "get", 200, strings.Replace(created, "9007199254740994", "1", 1)},
		{"failure on active", "get", 200, strings.Replace(created, `"failure":null`, `"failure":"x"`, 1)},
		{"failed without reason", "get", 200, strings.Replace(created, "CREATED", "FAILED", 1)},
		{"wrong location", "create", 201, created},
		{"repo mismatch", "create", 201, strings.Replace(created, repoID, pushID, 1)},
		{"target mismatch", "create", 201, strings.Replace(created, commit, previous, 1)},
		{"base mismatch", "create", 201, strings.Replace(created, `"base_head":null`, `"base_head":"`+previous+`"`, 1)},
		{"renew terminal", "renew", 200, pushReply("EXPIRED")},
		{"abort active", "abort", 200, created},
		{"unsealed", "reserve", 200, created},
		{"wrong echo", "stage", 200, `{"part":1}`},
		{"null echo", "stage", 200, `{"part":null}`},
		{"wrong status", "finalize", 201, pushReply("COMMITTED")},
		{"pending 200", "finalize", 200, pushReply("VERIFYING")},
		{"commit 202", "finalize", 202, pushReply("COMMITTED")},
		{"pending result", "finalize", 202, strings.Replace(pushReply("COMMITTED"), "COMMITTED", "VERIFYING", 1)},
		{"null result", "finalize", 200, strings.Replace(created, "CREATED", "COMMITTED", 1)},
		{"wrong result", "finalize", 200, strings.Replace(pushReply("COMMITTED"), `"result":"`+commit, `"result":"`+previous, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tlsClient(t, "", func(w http.ResponseWriter, r *http.Request) {
				if tc.name == "wrong location" {
					w.Header().Set("Location", "/api/v1/pushes/"+repoID)
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			})
			var err error
			switch tc.op {
			case "get":
				_, err = c.GetPush(ctx, pushID)
			case "create":
				_, err = c.CreatePush(ctx, repoID, protocol.CreatePush{Target: target, IdempotencyKey: "key"})
			case "renew":
				_, err = c.RenewPush(ctx, pushID)
			case "abort":
				_, err = c.AbortPush(ctx, pushID)
			case "reserve":
				_, err = c.Reserve(ctx, pushID, protocol.Seal{Parts: 1, ManifestHash: commit})
			case "stage":
				err = c.StagePart(ctx, pushID, 0, []byte(`[]`))
			case "finalize":
				_, err = c.Finalize(ctx, pushID)
			}
			if !errors.Is(err, ErrProtocol) {
				t.Errorf("got %v", err)
			}
		})
	}
}

func TestMissingInvalidPages(t *testing.T) {
	for _, tc := range []struct {
		name, cursor string
		limit        int
		body         string
	}{
		{"null array", "", 0, `{"missing":null,"next_cursor":null}`},
		{"null item", "", 0, `{"missing":[null],"next_cursor":null}`},
		{"invalid item", "", 0, `{"missing":["` + strings.ToUpper(commit) + `"],"next_cursor":null}`},
		{"missing key", "", 0, `{"missing":[]}`},
		{"empty continuation", "", 0, `{"missing":[],"next_cursor":"` + commit + `"}`},
		{"cursor mismatch", "", 1, `{"missing":["` + previous + `"],"next_cursor":"` + commit + `"}`},
		{"cursor loop", commit, 1, `{"missing":["` + commit + `"],"next_cursor":"` + commit + `"}`},
		{"duplicates", "", 0, `{"missing":["` + commit + `","` + commit + `"],"next_cursor":null}`},
		{"unordered", "", 0, `{"missing":["` + commit + `","` + previous + `"],"next_cursor":null}`},
		{"too many", "", 1, `{"missing":["` + previous + `","` + commit + `"],"next_cursor":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tlsClient(t, "", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, tc.body) })
			if _, err := c.Missing(context.Background(), pushID, tc.cursor, tc.limit); !errors.Is(err, ErrProtocol) {
				t.Errorf("got %v", err)
			}
		})
	}
}

func TestLostPushSessionResponse(t *testing.T) {
	for _, method := range []string{"GET", "DELETE"} {
		t.Run(method, func(t *testing.T) {
			var calls atomic.Int32
			c := tlsClient(t, "", func(w http.ResponseWriter, r *http.Request) {
				if r.RequestURI == "/api/v1/repos/"+repoID {
					io.WriteString(w, repoJSON)
					return
				}
				calls.Add(1)
				panic(http.ErrAbortHandler)
			})
			ctx := context.Background()
			if _, err := c.GetRepo(ctx, repoID); err != nil {
				t.Fatal(err)
			} // warm connection
			call := c.GetPush
			if method == "DELETE" {
				call = c.AbortPush
			}
			if _, err := call(ctx, pushID); !errors.Is(err, ErrUnavailable) || calls.Load() != 1 {
				t.Fatalf("lost reply: %v, calls: %d", err, calls.Load())
			}
		})
	}
}
