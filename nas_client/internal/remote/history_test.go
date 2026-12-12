package remote

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"rag.local/client/internal/protocol"
	"rag.local/nas/pkg/objectfmt"
)

func commitRecord(t *testing.T, parent *objectfmt.ID, message string) protocol.CommitRecord {
	t.Helper()
	obj := objectfmt.CommitData{Author: "alice", Message: message, Time: 1780000000000000001, Root: objectfmt.ID{42}}
	if parent != nil {
		obj.Parents = []objectfmt.ID{*parent}
	}
	id, err := obj.ID()
	if err != nil {
		t.Fatal(err)
	}
	return protocol.CommitRecord{ID: id, Parent: parent, Root: obj.Root, TimeNS: obj.Time, Author: obj.Author, Message: message, Retained: true, Summary: json.RawMessage(`{"future":9007199254740993}`)}
}

func TestHistoryChainAndCursor(t *testing.T) {
	first := commitRecord(t, nil, "first")
	second := commitRecord(t, &first.ID, "second")
	third := commitRecord(t, &second.ID, "third")
	first.Retained = false
	for _, tc := range []struct {
		name  string
		page  protocol.CommitPage
		valid bool
	}{
		{"inclusive", protocol.CommitPage{Commits: []protocol.CommitRecord{second, first}}, true},
		{"wrong start", protocol.CommitPage{Commits: []protocol.CommitRecord{third, second}, NextCursor: &first.ID}, false},
		{"missing parent", protocol.CommitPage{Commits: []protocol.CommitRecord{second}}, false},
		{"wrong continuation", protocol.CommitPage{Commits: []protocol.CommitRecord{second}, NextCursor: &third.ID}, false},
		{"wrong linkage", protocol.CommitPage{Commits: []protocol.CommitRecord{second, third}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := tlsClient(t, "", func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Query().Get("cursor") != second.ID.String() {
					t.Errorf("wrong cursor: %s", r.RequestURI)
				}
				if err := json.NewEncoder(w).Encode(tc.page); err != nil {
					t.Error(err)
				}
			})
			out, err := client.History(context.Background(), repoID, second.ID.String(), 2)
			if tc.valid {
				if err != nil || len(out.Commits) != 2 || out.Commits[1].Retained || string(out.Commits[1].Summary) != string(first.Summary) {
					t.Fatalf("bad history: %+v %v", out, err)
				}
			} else if !errors.Is(err, ErrProtocol) {
				t.Fatalf("accepted invalid page: %v", err)
			}
		})
	}
}

func TestLongHistoryAndTampering(t *testing.T) {
	var page protocol.CommitPage
	var parent *objectfmt.ID
	for i := 0; i < 12; i++ {
		item := commitRecord(t, parent, strings.Repeat("<", 4096))
		parent = &item.ID
		page.Commits = append([]protocol.CommitRecord{item}, page.Commits...)
	}
	body, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	if len(body) <= maxReplyBytes {
		t.Fatal("fixture should exceed metadata response limit")
	}
	for _, bad := range []bool{false, true} {
		client := tlsClient(t, "", func(w http.ResponseWriter, r *http.Request) {
			text := string(body)
			if bad {
				text = strings.Replace(text, "alice", "bob", 1)
			}
			io.WriteString(w, text)
		})
		_, err = client.History(context.Background(), repoID, "", 12)
		if bad && !errors.Is(err, ErrProtocol) || !bad && err != nil {
			t.Fatalf("tampered=%v: %v", bad, err)
		}
	}
}
