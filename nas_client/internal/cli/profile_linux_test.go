package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestAgentProfileBeforeCredentials(t *testing.T) {
	isolate(t)
	t.Setenv("XDG_CONFIG_HOME", "")
	dir := filepath.Join(os.Getenv("HOME"), ".rag_nas")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// No credential or certificate exists. Discovery must not read either.
	data := `default_remote = 'lab'
[remotes.lab]
url = 'https://nas.example:8443/'
account = 'alice'
scopes = 'repo:read,repo:write'
expires_at = '2030-06-01T00:00:00Z'
token_file = 'never-print.token'
ca_file = 'private-directory/never-print.pem'
[remotes.old]
url = 'https://archive.example'
token_file = 'other.token'
`
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	out, stderr := invoke(t, 0, "--json", "config", "show")
	var result struct {
		OK   bool           `json:"ok"`
		Data map[string]any `json:"data"`
	}
	want := map[string]any{
		"remote": "lab", "url": "https://nas.example:8443", "auth": "device_token",
		"account": "alice", "scopes": []any{"repo:read", "repo:write"}, "expires_at": "2030-06-01T00:00:00Z",
	}
	if stderr != "" || json.Unmarshal([]byte(out), &result) != nil || !result.OK || !reflect.DeepEqual(result.Data, want) {
		t.Fatal("unexpected fields in saved profile")
	}
	text, _ := invoke(t, 0, "--language", "zh-Hant", "config", "show")
	if !strings.Contains(text, "登記帳號: alice") || strings.Contains(text, "never-print") {
		t.Fatal("expected a localized profile without credential paths")
	}
	other, _ := invoke(t, 0, "--remote", "old", "--json", "config", "show")
	if strings.Contains(other, "alice") || strings.Contains(other, "account") || !strings.Contains(other, "archive.example") {
		t.Fatal("unexpected identity for legacy remote")
	}
	invoke(t, 3, "config", "validate")
	invoke(t, 2, "--remote", "missing", "config", "show")
}
