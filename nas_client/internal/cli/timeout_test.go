package cli

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestTimeoutArguments(t *testing.T) {
	isolate(t)
	for _, value := range []string{"", "0", "-1s", "90", "999999999h", testToken} {
		out, stderr := invoke(t, 2, "push", "--timeout="+value, "--json")
		var reply envelope
		if stderr != "" || json.Unmarshal([]byte(out), &reply) != nil || reply.Error == nil || reply.Error.Code != "invalid_timeout" {
			t.Fatal("expected a safe invalid_timeout diagnostic before opening the workspace")
		}
	}
	_, stderr := invoke(t, 2, "--language", "zh-Hant", "--timeout", "bad", "quota")
	if !strings.Contains(stderr, "大於零") || !strings.Contains(stderr, "2h30m") {
		t.Error("expected a localized example with a unit")
	}
}

func TestCommandBudget(t *testing.T) {
	c := &cli{}
	start := time.Now()
	ctx, cancel := c.operationContext(context.Background())
	defer cancel()
	deadline, ok := ctx.Deadline()
	if !ok || deadline.Before(start.Add(time.Hour)) || deadline.After(time.Now().Add(time.Hour)) {
		t.Fatal("expected a one-hour command deadline")
	}
	parent, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	c.limit = 3 * time.Hour
	child, done := c.operationContext(parent)
	defer done()
	got, _ := child.Deadline()
	want, _ := parent.Deadline()
	if !got.Equal(want) {
		t.Fatal("--timeout must not extend the caller's deadline")
	}
}

func TestTimeoutPrecedenceAndCancellation(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires a private token file")
	}
	isolate(t)
	canceled := make(chan struct{}, 1)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/me/quota" {
			// No response headers: model a server still computing its answer.
			select {
			case <-r.Context().Done():
				canceled <- struct{}{}
			case <-time.After(4 * time.Second):
				t.Error("server request outlived the command")
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"language":"en"}`)
	}))
	defer srv.Close()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.toml")
	for name, data := range map[string][]byte{
		"config.toml": []byte(fmt.Sprintf("timeout='1ns'\n[remotes.lab]\nurl=%q\ntoken_file='token'\nca_file='ca.pem'\n", srv.URL)),
		"token":       []byte(testToken),
		"ca.pem":      pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	out, _ := invoke(t, 5, "--config", cfg, "--json", "language", "get")
	if !strings.Contains(out, `"code":"timeout"`) {
		t.Fatalf("saved timeout: %s", out)
	}
	invoke(t, 0, "--timeout", "2h30m", "--config", cfg, "language", "get")
	out, stderr := invoke(t, 5, "quota", "--config", cfg, "--json", "--timeout", "400ms")
	if stderr != "" || !strings.Contains(out, `"code":"timeout"`) || !strings.Contains(out, "--timeout") {
		t.Fatalf("flag timeout: %s %s", out, stderr)
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("expired request was not canceled on the server")
	}
}
