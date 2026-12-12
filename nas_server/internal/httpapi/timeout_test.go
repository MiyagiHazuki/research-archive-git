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
	"rag.local/nas/internal/transaction"
)

// Use the real bearer checks and HTTP server, but hold the reservation long
// enough to exceed a deliberately short socket write deadline.
type slowReserve struct {
	auth.TokenStore
	RepoStore
	Pushes
}

func (slowReserve) FindToken(ctx context.Context, _ [32]byte) (auth.Grant, error) {
	// Simulate waiting for another reservation to release the DB connection.
	select {
	case <-time.After(300 * time.Millisecond):
		return auth.Grant{Username: "alice", Permissions: 2, ExpiresAt: time.Now().Add(time.Hour)}, nil
	case <-ctx.Done():
		return auth.Grant{}, ctx.Err()
	}
}

func (slowReserve) AccountLanguage(context.Context, auth.Grant) (string, error) {
	return "", nil
}

func (slowReserve) Reserve(ctx context.Context, _, _ string, _ transaction.Seal) (transaction.Session, error) {
	select {
	case <-time.After(400 * time.Millisecond):
		// A typed refusal lets the test distinguish the handler's response
		// from a timeout or a broken stream.
		return transaction.Session{}, transaction.ErrBusy
	case <-ctx.Done():
		return transaction.Session{}, ctx.Err()
	}
}

func TestSnapshotWorkOutlivesWriteTimeout(t *testing.T) {
	for _, proto := range []string{"HTTP/1.1", "HTTP/2.0"} {
		t.Run(proto, func(t *testing.T) {
			store := slowReserve{}
			srv := httptest.NewUnstartedServer(New(auth.NewTokens(store, nil), store, store))
			srv.EnableHTTP2 = proto == "HTTP/2.0"
			srv.Config.WriteTimeout = 200 * time.Millisecond
			srv.StartTLS()
			defer srv.Close()
			body := `{"parts":1,"manifest_hash":"` + strings.Repeat("a", 64) + `"}`
			req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/pushes/"+strings.Repeat("b", 32)+"/reserve", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer rag1~"+strings.Repeat("A", 43))
			req.Header.Set("Content-Type", "application/json")
			client := srv.Client()
			client.Timeout = 5 * time.Second
			res, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.Proto != proto || res.StatusCode != http.StatusConflict {
				t.Fatalf("delayed reserve returned %s %s", res.Proto, res.Status)
			}
			var reply errorBody
			if err := json.NewDecoder(res.Body).Decode(&reply); err != nil || reply.Code != "busy" || !reply.Retryable {
				t.Fatalf("lost delayed response: %v, %v", reply, err)
			}
		})
	}
}
