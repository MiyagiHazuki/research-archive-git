package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"rag.local/nas/internal/auth"
)

// Only requests that get past admission can consume credentials, bodies or
// storage. A control request should still reach authentication immediately.
func TestSnapshotAdmission(t *testing.T) {
	type store struct{ RepoStore }
	type services struct {
		Pushes
		Histories
	}
	h := newHandler(auth.NewTokens(nil, nil), store{}, services{})
	for range 2 {
		if !h.admitSnapshot(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil)) {
			t.Fatal("cannot acquire two snapshot slots")
		}
	}
	const partPath = "/api/v1/pushes/abc/manifest/0"
	small := httptest.NewRecorder()
	h.ServeHTTP(small, httptest.NewRequest("PUT", partPath, strings.NewReader("[]")))
	if small.Code != http.StatusUnauthorized {
		t.Fatalf("small part blocked by large manifests: %d", small.Code)
	}
	blocked := httptest.NewRequest("PUT", partPath, strings.NewReader("[]"))
	blocked.ContentLength = -1
	blocked.Header.Set("Accept-Language", "zh-Hant")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, blocked)
	var e errorBody
	if w.Code != 503 || w.Header().Get("Retry-After") != "1" || w.Header().Get("Content-Language") != "zh-Hant" || json.Unmarshal(w.Body.Bytes(), &e) != nil || e.Code != "busy" || !e.Retryable {
		t.Fatalf("unusable backpressure response: %d %s", w.Code, w.Body.String())
	}
	for _, path := range []string{"/api/v1/repos/abc/head", "/api/v1/pushes/abc", "/api/v1/pulls/abc/objects/xyz"} {
		out := httptest.NewRecorder()
		h.ServeHTTP(out, httptest.NewRequest(http.MethodGet, path, nil))
		if out.Code != http.StatusUnauthorized {
			t.Fatalf("control endpoint %s blocked by large manifests: %d", path, out.Code)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if h.admitSnapshot(httptest.NewRecorder(), blocked.WithContext(ctx)) || time.Since(start) > 500*time.Millisecond {
		t.Fatal("canceled request waited for a slot")
	}
	<-h.snapshots
	for range 3 {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, blocked)
		if w.Code != http.StatusUnauthorized || len(h.snapshots) != 1 {
			t.Fatal("early refusal leaked a slot")
		}
	}
}
