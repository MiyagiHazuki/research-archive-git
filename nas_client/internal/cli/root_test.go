package cli

import (
	"bytes"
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
	"sync/atomic"
	"testing"
)

const testToken = "rag1~" + "abcdefghijklmnopqrstuvwxy0123456789ABCDEFGH"

func isolate(t *testing.T) {
	t.Helper()
	t.Setenv("RAG_LANGUAGE", "")
	t.Setenv("LC_ALL", "en_US.UTF-8")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
}

func invoke(t *testing.T, want int, args ...string) (string, string) {
	t.Helper()
	var out, stderr bytes.Buffer
	exit := Run(context.Background(), args, &out, &stderr)
	if strings.Contains(out.String()+stderr.String(), testToken) {
		t.Fatal("token leaked into command output")
	}
	if exit != want {
		t.Fatalf("exit %d, want %d; stdout=%s stderr=%s", exit, want, out.String(), stderr.String())
	}
	return out.String(), stderr.String()
}

func TestOfflineHelpAndUsage(t *testing.T) {
	isolate(t)
	for _, tc := range []struct {
		args     []string
		includes []string
	}{
		{[]string{"--help"}, []string{"Commands:", "repo", "skill", "--config", "--timeout DURATION", "1h"}},
		{[]string{"push", "--language=zh-Hant", "--help"}, []string{"--timeout DURATION", "總時限", "1h"}},
		{[]string{"--language=zh-Hans", "help", "resume"}, []string{"--timeout DURATION", "总时限", "1h"}},
		{[]string{"--language=zh-Hant", "help", "skill"}, []string{"內建", "rag skill [server|client]"}},
		{[]string{"--language=zh-Hans", "skill", "--help"}, []string{"内置", "rag skill [server|client]"}},
		{[]string{"repo", "list", "--language", "zh-Hant", "--help"}, []string{"每頁", "--cursor", "--remote"}},
		{[]string{"--language=zh-CN", "help", "repo", "delete"}, []string{"删除", "--confirm", "--json"}},
	} {
		out, stderr := invoke(t, 0, tc.args...)
		if stderr != "" {
			t.Fatalf("unexpected diagnostics: %s", stderr)
		}
		for _, s := range tc.includes {
			if !strings.Contains(out, s) {
				t.Errorf("missing %q from help: %s", s, out)
			}
		}
	}
	for _, args := range [][]string{
		{"--json", "skill", "../config.toml"}, {"--json", "skill", "client", "server"},
		{"--json", "repo", "get", "bad"}, {"repo", "list", "--limit=0", "--json"},
		{"--json", "--language=xx", "capabilities"}, {"--json", "--language=", "--help"},
		{"--json", "language", "set", "anything"}, {"--json", "repo", "create", "../bad"},
		{testToken, "--json"}, {"--json", "--token", testToken, "quota"},
		{"--json", "log", strings.Repeat("0", 32), "--cursor", "bad"},
		{"--json", "prune", strings.Repeat("0", 32), strings.Repeat("b", 64)},
		{"--json", "restore", strings.Repeat("0", 64), "."},
	} {
		out, stderr := invoke(t, 2, args...)
		var response envelope
		if stderr != "" || json.Unmarshal([]byte(out), &response) != nil || response.OK || response.Error == nil || response.Error.Code == "" {
			t.Errorf("expected single JSON diagnostic, got stdout=%q stderr=%q", out, stderr)
		}
	}
}

func TestOfflineValidationConfirmationAndRemoteErrors(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("private token file checks require Linux")
	}
	isolate(t)
	const id = "1234567890abcdef1234567890abcdef"
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+testToken {
			t.Error("missing bearer")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/me/language":
			if r.Header.Get("Accept-Language") != "zh-Hant" {
				t.Error("language override missing")
			}
			fmt.Fprint(w, `{"language":null}`)
		case "/api/v1/me/quota":
			if r.Header.Get("Accept-Language") != "" {
				t.Error("ambient locale was sent")
			}
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprintf(w, `{"code":"maintenance","message":"retry \u001b %s","retryable":true,"details":{"reason":"%s","unsafe":"hide me","limit":9007199254740993}}`, testToken, testToken)
		default:
			t.Error("unexpected endpoint", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "client.toml")
	for name, contents := range map[string][]byte{
		"client.toml": []byte(fmt.Sprintf("[remotes.local]\nurl = %q\ntoken_file = 'token'\nca_file = 'ca.pem'\n", server.URL)),
		"token":       []byte(testToken + "\n"),
		"ca.pem":      pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), contents, 0600); err != nil {
			t.Fatal(err)
		}
	}
	invoke(t, 0, "--config", path, "config", "validate")
	_, stderr := invoke(t, 2, "repo", "delete", id, "--config", path)
	if !strings.Contains(stderr, "--confirm") || calls.Load() != 0 {
		t.Fatal("unexpected remote activity or unclear delete prompt")
	}
	out, _ := invoke(t, 0, "--config", path, "--language=zh-TW", "language", "get")
	if !strings.Contains(out, "未設定") {
		t.Fatal("null language preference was not displayed")
	}
	out, stderr = invoke(t, 5, "--config", path, "quota", "--json")
	if stderr != "" || !json.Valid([]byte(out)) || strings.Contains(out, "hide me") || strings.Contains(out, `\u001b`) {
		t.Fatal("unsafe diagnostic")
	}
	for _, want := range []string{`"error":`, `"code":"maintenance"`, `"retryable":true`, `"retry_after":"1"`, `"reason":"[redacted]"`, "9007199254740993"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s: %s", want, out)
		}
	}
	_, stderr = invoke(t, 5, "--config", path, "quota")
	if !strings.Contains(stderr, "[redacted]") {
		t.Error("expected a redacted text diagnostic")
	}
	if calls.Load() != 3 {
		t.Error("unexpected preflight or automatic retries")
	}
}
