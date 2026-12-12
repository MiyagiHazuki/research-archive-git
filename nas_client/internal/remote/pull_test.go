package remote

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"rag.local/client/internal/protocol"
	"rag.local/nas/pkg/objectfmt"
)

const (
	pullPath = "/api/v1/pulls/" + nextID
	pullJSON = `{"id":"` + nextID + `","repo_id":"` + repoID + `","operation":"pull","base_head":null,"target":"` + commit + `","state":"RESERVED","created_ns":9007199254740993,"expires_ns":9007199254740994,"result":null,"failure":null}`
)

func TestPullSessions(t *testing.T) {
	ctx := context.Background()
	target, _ := objectfmt.ParseID(commit)
	var calls atomic.Int32
	c := tlsClient(t, "en", func(w http.ResponseWriter, r *http.Request) {
		want := `{}`
		if calls.Add(1) == 2 {
			want = `{"commit":"` + commit + `"}`
		}
		body, err := io.ReadAll(r.Body)
		if r.Method != "POST" || r.RequestURI != "/api/v1/repos/"+repoID+"/pulls" || r.Header.Get("Content-Type") != "application/json" || err != nil || string(body) != want {
			t.Errorf("create pull: %s %s %q (%v)", r.Method, r.RequestURI, body, err)
		}
		w.Header().Set("Location", pullPath)
		w.WriteHeader(201)
		io.WriteString(w, pullJSON)
	})
	for i, selected := range []*objectfmt.ID{nil, &target} {
		s, err := c.CreatePull(ctx, repoID, selected)
		if err != nil || s.ID != nextID || s.Target != target || s.State != "RESERVED" || int(calls.Load()) != i+1 {
			t.Fatalf("create: %+v, %v", s, err)
		}
	}
	closed := strings.Replace(pullJSON, "RESERVED", "ABORTED", 1)
	c = transcript(t, "zh-Hans",
		exchangeStep{"GET " + pullPath, "", 200, pullJSON},
		exchangeStep{"POST " + pullPath + "/renew", "", 200, pullJSON},
		exchangeStep{"DELETE " + pullPath, "", 200, closed},
		exchangeStep{"GET " + pullPath, "", 200, closed},
	)
	if s, err := c.GetPull(ctx, nextID); err != nil || s.Target != target || s.CreatedNS != 9007199254740993 {
		t.Fatalf("get: %+v, %v", s, err)
	}
	if s, err := c.RenewPull(ctx, nextID); err != nil || s.ExpiresNS != 9007199254740994 {
		t.Fatalf("renew: %+v, %v", s, err)
	}
	if s, err := c.ClosePull(ctx, nextID); err != nil || s.State != "ABORTED" {
		t.Fatalf("close: %+v, %v", s, err)
	}
	if s, err := c.GetPull(ctx, nextID); err != nil || s.State != "ABORTED" {
		t.Fatalf("get closed: %+v, %v", s, err)
	}
}

func TestBadPullSessions(t *testing.T) {
	ctx := context.Background()
	target, _ := objectfmt.ParseID(commit)
	for _, tc := range []struct {
		name, op string
		status   int
		body     string
	}{
		{"wrong status", "create", 200, pullJSON},
		{"wrong location", "create", 201, pullJSON},
		{"wrong repo", "create", 201, strings.Replace(pullJSON, repoID, nextID, 1)},
		{"wrong target", "create", 201, strings.Replace(pullJSON, commit, previous, 1)},
		{"wrong session", "get", 200, strings.Replace(pullJSON, nextID, repoID, 1)},
		{"wrong operation", "get", 200, strings.Replace(pullJSON, "pull", "push", 1)},
		{"wrong state", "get", 200, strings.Replace(pullJSON, "RESERVED", "COMMITTED", 1)},
		{"missing base", "get", 200, strings.Replace(pullJSON, `,"base_head":null`, "", 1)},
		{"nonnull base", "get", 200, strings.Replace(pullJSON, `"base_head":null`, `"base_head":"`+commit+`"`, 1)},
		{"nonnull result", "get", 200, strings.Replace(pullJSON, `"result":null`, `"result":"`+commit+`"`, 1)},
		{"null target", "get", 200, strings.Replace(pullJSON, `"`+commit+`"`, `null`, 1)},
		{"expired renewal", "renew", 200, strings.Replace(pullJSON, "RESERVED", "EXPIRED", 1)},
		{"unclosed lease", "close", 200, pullJSON},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tlsClient(t, "", func(w http.ResponseWriter, r *http.Request) {
				if tc.name == "wrong location" {
					w.Header().Set("Location", "/api/v1/pulls/"+repoID)
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			})
			var err error
			switch tc.op {
			case "create":
				_, err = c.CreatePull(ctx, repoID, &target)
			case "get":
				_, err = c.GetPull(ctx, nextID)
			case "renew":
				_, err = c.RenewPull(ctx, nextID)
			case "close":
				_, err = c.ClosePull(ctx, nextID)
			}
			if !errors.Is(err, ErrProtocol) {
				t.Errorf("got %v", err)
			}
		})
	}
}

func TestPullManifestShortPage(t *testing.T) {
	// Each File is valid by itself. Together they exceed the decoded 4 MiB
	// budget, while their combined JSON fits under the wire limit.
	file := objectfmt.FileData{Size: 53000, Blocks: make([]objectfmt.BlockRef, 53000)}
	for i := range file.Blocks {
		file.Blocks[i].Length = 1
	}
	var files [2]protocol.Descriptor
	for i := range files {
		file.Mtime = int64(i)
		raw, err := file.Encode()
		if err != nil {
			t.Fatal(err)
		}
		id, err := objectfmt.PayloadID(objectfmt.File, raw)
		if err != nil {
			t.Fatal(err)
		}
		files[i] = protocol.Descriptor{ID: id, Kind: objectfmt.File, Size: int64(len(raw)), Payload: raw}
	}
	if files[0].ID.String() > files[1].ID.String() {
		files[0], files[1] = files[1], files[0]
	}
	cursor := files[0].ID.String()
	page := func(objects []protocol.Descriptor, next *string) string {
		raw, err := json.Marshal(protocol.ManifestPage{Objects: objects, NextCursor: next})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	c := transcript(t, "",
		exchangeStep{"GET " + pullPath + "/manifest", "", 200, page(files[:1], &cursor)},
		exchangeStep{"GET " + pullPath + "/manifest?cursor=" + cursor + "&limit=256", "", 200, page(files[1:], nil)},
		exchangeStep{"GET " + pullPath + "/manifest", "", 200, page(files[:], nil)},
	)
	ctx := context.Background()
	first, err := c.PullManifest(ctx, nextID, "", 0)
	if err != nil || len(first.Objects) != 1 || first.NextCursor == nil || *first.NextCursor != cursor || !bytes.Equal(first.Objects[0].Payload, files[0].Payload) {
		t.Fatalf("first page: %v", err)
	}
	last, err := c.PullManifest(ctx, nextID, *first.NextCursor, 256)
	if err != nil || len(last.Objects) != 1 || last.Objects[0].ID != files[1].ID || last.NextCursor != nil {
		t.Fatalf("last page: %v", err)
	}
	if _, err := c.PullManifest(ctx, nextID, "", 0); !errors.Is(err, ErrProtocol) {
		t.Errorf("oversized metadata page: %v", err)
	}
}

func TestPullManifestEncoding(t *testing.T) {
	// These encodings would all decode to the same empty File with Go's
	// default []byte unmarshaler, so its size and digest alone are insufficient.
	raw, err := (objectfmt.FileData{}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	id, err := objectfmt.PayloadID(objectfmt.File, raw)
	if err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString(raw)
	const path = "GET " + pullPath + "/manifest?limit=2"
	block := strings.Repeat("0", 64)
	step := func(payload string) exchangeStep {
		return exchangeStep{path, "", 200, `{"objects":[{"id":"` + block + `","kind":1,"size":4194304},{"id":"` + id.String() + `","kind":2,"size":` + strconv.Itoa(len(raw)) + `,"payload":` + payload + `}],"next_cursor":null}`}
	}
	c := transcript(t, "", step(strconv.Quote(encoded)),
		step(`"\n`+encoded+`"`), step(`[`+strings.Repeat("0,", len(raw)-1)+`0]`),
		step(strconv.Quote(strings.TrimSuffix(encoded, "A=")+"B=")))
	ctx := context.Background()
	page, err := c.PullManifest(ctx, nextID, "", 2)
	if err != nil || len(page.Objects) != 2 || page.Objects[0].Payload != nil || !bytes.Equal(page.Objects[1].Payload, raw) {
		t.Fatalf("valid page: %+v, %v", page, err)
	}
	for _, name := range []string{"line break", "integer array", "nonzero pad bits"} {
		if _, err := c.PullManifest(ctx, nextID, "", 2); !errors.Is(err, ErrProtocol) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRejectPullManifest(t *testing.T) {
	const block = `{"id":"` + commit + `","kind":1,"size":10}`
	const head = `{"objects":[`
	const tail = `],"next_cursor":null}`
	const prefix = `{"id":"` + commit + `","kind":2,"size":1,"payload":`
	for _, tc := range []struct{ name, cursor, body string }{
		{"null objects", "", `{"objects":null,"next_cursor":null}`},
		{"missing cursor", "", head + block + `]}`},
		{"empty continuation", "", head + `],"next_cursor":"` + commit + `"}`},
		{"wrong cursor", "", head + block + `],"next_cursor":"` + previous + `"}`},
		{"repeated cursor", commit, head + block + tail},
		{"unsorted", "", head + block + `,` + strings.Replace(block, commit, previous, 1) + tail},
		{"duplicate object", "", head + block + `,` + block + tail},
		{"null element", "", head + `null` + tail},
		{"missing kind", "", head + strings.Replace(block, `,"kind":1`, "", 1) + tail},
		{"duplicate key", "", head + strings.Replace(block, `"size":10`, `"size":10,"size":10`, 1) + tail},
		{"null id", "", head + strings.Replace(block, `"`+commit+`"`, `null`, 1) + tail},
		{"null size", "", head + strings.Replace(block, `"size":10`, `"size":null`, 1) + tail},
		{"oversized block", "", head + strings.Replace(block, `"size":10`, `"size":4194305`, 1) + tail},
		{"null payload", "", head + strings.TrimSuffix(block, "}") + `,"payload":null}` + tail},
		{"block with payload", "", head + strings.TrimSuffix(block, "}") + `,"payload":"YQ=="}` + tail},
		{"missing payload", "", head + strings.Replace(block, `"kind":1`, `"kind":2`, 1) + tail},
		{"malformed payload", "", head + prefix + `"#"}` + tail},
		{"wrong digest", "", head + prefix + `"YQ=="}` + tail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tlsClient(t, "", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, tc.body) })
			if _, err := c.PullManifest(context.Background(), nextID, tc.cursor, 0); !errors.Is(err, ErrProtocol) {
				t.Errorf("got %v", err)
			}
		})
	}
}

func TestPullArguments(t *testing.T) {
	ctx := context.Background()
	c := tlsClient(t, "", func(http.ResponseWriter, *http.Request) { t.Error("bad input reached server") })
	_, a := c.CreatePull(ctx, "../", nil)
	_, b := c.GetPull(ctx, strings.ToUpper(nextID))
	_, d := c.PullManifest(ctx, nextID, "bogus", 1)
	_, e := c.PullManifest(ctx, nextID, "", 257)
	for _, err := range []error{a, b, d, e} {
		if !errors.Is(err, ErrArgument) {
			t.Errorf("got %v", err)
		}
	}
	for _, args := range [][2]int64{{0, 0}, {objectfmt.MaxBlockBytes + 1, 0}, {4, -1}, {4, 5}} {
		if body, _, err := c.Download(ctx, nextID, objectfmt.ID{}, args[0], args[1]); body != nil || !errors.Is(err, ErrArgument) {
			t.Errorf("%v: %v", args, err)
		}
	}
}

func blockHeaders(w http.ResponseWriter, size int) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(size))
	w.Header().Set("ETag", `"`+commit+`"`)
}

func TestDownloadRanges(t *testing.T) {
	id, _ := objectfmt.ParseID(commit)
	const raw = "\x00a\xff\nbc"
	var calls atomic.Int32
	c := tlsClient(t, "en", func(w http.ResponseWriter, r *http.Request) {
		i := int(calls.Add(1))
		if r.Method != "GET" || r.RequestURI != pullPath+"/objects/"+commit || r.Header.Get("Accept") != "application/octet-stream" {
			t.Errorf("bad download request: %s %s", r.Method, r.RequestURI)
		}
		ranges := r.Header.Values("Range")
		if i == 1 && len(ranges) != 0 || i > 1 && (len(ranges) != 1 || ranges[0] != "bytes=2-") {
			t.Errorf("request %d: %v", i, ranges)
		}
		switch i {
		case 1, 3:
			blockHeaders(w, len(raw))
			io.WriteString(w, raw)
		case 2:
			blockHeaders(w, len(raw)-2)
			w.Header().Set("Content-Range", "bytes 2-5/6")
			w.WriteHeader(206)
			io.WriteString(w, raw[2:])
		case 4:
			w.Header().Set("Content-Range", "bytes */2")
			w.WriteHeader(416)
			io.WriteString(w, `{"code":"invalid_range","message":"range","retryable":false,"details":null}`)
		default:
			t.Error("unexpected retry")
		}
	})
	ctx := context.Background()
	for i, tc := range []struct{ offset, start int64 }{{0, 0}, {2, 2}, {2, 0}} {
		body, start, err := c.Download(ctx, nextID, id, int64(len(raw)), tc.offset)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(body)
		closeErr := body.Close()
		if err != nil || closeErr != nil || start != tc.start || string(got) != raw[tc.start:] || int(calls.Load()) != i+1 {
			t.Errorf("download %d: start=%d got=%q read=%v close=%v", i, start, got, err, closeErr)
		}
	}
	body, _, err := c.Download(ctx, nextID, id, 2, 2)
	var api *protocol.APIError
	if body != nil || !errors.As(err, &api) || api.Status != 416 || api.Code != "invalid_range" || calls.Load() != 4 {
		t.Errorf("range refusal: %v, calls: %d", err, calls.Load())
	}
}

func TestDownloadRejectHeaders(t *testing.T) {
	id, _ := objectfmt.ParseID(commit)
	for _, tc := range []struct {
		name         string
		status       int
		offset       int64
		field, value string
	}{
		{"wrong status", 201, 0, "", ""},
		{"missing etag", 206, 2, "ETag", ""},
		{"unquoted etag", 206, 2, "ETag", commit},
		{"wrong etag", 200, 0, "ETag", `"` + previous + `"`},
		{"wrong type", 206, 2, "Content-Type", "text/plain"},
		{"encoded", 200, 0, "Content-Encoding", "gzip"},
		{"wrong length", 206, 2, "Content-Length", "6"},
		{"no length", 200, 0, "Content-Length", ""},
		{"missing range", 206, 2, "Content-Range", ""},
		{"wrong start", 206, 2, "Content-Range", "bytes 1-5/6"},
		{"wrong end", 206, 2, "Content-Range", "bytes 2-4/6"},
		{"wrong total", 206, 2, "Content-Range", "bytes 2-5/7"},
		{"duplicate range", 206, 2, "Content-Range", "bytes 2-5/6"},
		{"unsolicited partial", 206, 0, "Content-Range", "bytes 0-5/6"},
		{"range on full", 200, 2, "Content-Range", "bytes 0-5/6"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tlsClient(t, "", func(w http.ResponseWriter, r *http.Request) {
				blockHeaders(w, 6)
				if tc.status == 206 {
					blockHeaders(w, 6-int(tc.offset))
					w.Header().Set("Content-Range", "bytes 2-5/6")
				}
				switch {
				case tc.name == "duplicate range":
					w.Header().Add(tc.field, tc.value)
				case tc.value == "":
					w.Header().Del(tc.field)
				default:
					w.Header().Set(tc.field, tc.value)
				}
				w.WriteHeader(tc.status)
				w.(http.Flusher).Flush()
			})
			body, _, err := c.Download(context.Background(), nextID, id, 6, tc.offset)
			if body != nil {
				body.Close()
			}
			if body != nil || !errors.Is(err, ErrProtocol) {
				t.Errorf("got %v", err)
			}
		})
	}
}

func TestDownloadInterrupted(t *testing.T) {
	id, _ := objectfmt.ParseID(commit)
	for _, mode := range []string{"truncated", "cancel", "close"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c := tlsClient(t, "", func(w http.ResponseWriter, r *http.Request) {
				blockHeaders(w, 6)
				io.WriteString(w, "ab")
				w.(http.Flusher).Flush()
				if mode != "truncated" {
					select {
					case <-r.Context().Done():
					case <-time.After(3 * time.Second):
						t.Error("request remained open")
					}
				}
			})
			body, _, err := c.Download(ctx, nextID, id, 6, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer body.Close()
			prefix := make([]byte, 2)
			if _, err := io.ReadFull(body, prefix); err != nil || string(prefix) != "ab" {
				t.Fatalf("prefix: %q, %v", prefix, err)
			}
			if mode == "close" {
				return
			}
			want := io.ErrUnexpectedEOF
			if mode == "cancel" {
				cancel()
				want = context.Canceled
			}
			if _, err := io.ReadAll(body); !errors.Is(err, want) || !errors.Is(err, ErrUnavailable) {
				t.Errorf("interrupted body: %v", err)
			}
		})
	}
}
