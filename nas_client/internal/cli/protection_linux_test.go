//go:build linux && cgo

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestPrivateProfileTreeProtectedWithOtherConfig(t *testing.T) {
	isolate(t)
	home := os.Getenv("HOME")
	private := filepath.Join(home, ".rag_nas")
	child := filepath.Join(private, "keys")
	if err := os.MkdirAll(child, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := filepath.Join(t.TempDir(), "other.toml")
	if err := os.WriteFile(cfg, []byte("language='en'"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{home, private, child} {
		out, _ := invoke(t, 2, "--config", cfg, "--json", "status", path)
		var reply envelope
		if json.Unmarshal([]byte(out), &reply) != nil || reply.Error == nil || reply.Error.Code != "unsafe_path" {
			t.Fatalf("private settings not protected: %s", path)
		}
	}
}

func TestProtectedPathsRefusedBeforeWorkspaceRegistration(t *testing.T) {
	isolate(t)
	for _, tc := range []struct {
		name, config, token, ca string
	}{
		{"config", "data/client.toml", "unused.token", "ca.pem"},
		{"other remote token", "config.toml", "data/unused.token", "ca.pem"},
		{"other remote CA", "config.toml", "unused.token", "data/ca.pem"},
		{"aliased parent", "config.toml", "alias/unused.token", "ca.pem"},
		{"future token under alias", "config.toml", "alias/future/token", "ca.pem"},
		{"link in workspace", "config.toml", "unused.token", "data/public-link"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			state := filepath.Join(base, "state")
			t.Setenv("XDG_STATE_HOME", state)
			root := filepath.Join(base, "data")
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			for path, target := range map[string]string{"alias": "data", "data/public-link": "../ca.pem"} {
				if err := os.Symlink(target, filepath.Join(base, path)); err != nil {
					t.Fatal(err)
				}
			}
			cfg := filepath.Join(base, tc.config)
			contents := fmt.Sprintf(`default_remote = "primary"
[remotes.primary]
url = "https://example.invalid"
token_file = "primary.token"
[remotes.other]
url = "https://other.invalid"
token_file = %q
ca_file = %q
`, tc.token, tc.ca)
			for path, content := range map[string]string{cfg: contents, base + "/ca.pem": "public", root + "/unused.token": testToken} {
				if err := os.WriteFile(path, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			out, _ := invoke(t, 2, "--config", cfg, "--json", "status", root)
			var reply envelope
			if json.Unmarshal([]byte(out), &reply) != nil || reply.Error == nil || reply.Error.Code != "unsafe_path" {
				t.Fatal("expected an unsafe_path diagnostic")
			}
			if _, err := os.Lstat(state); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("rejected workspace left state behind: %v", err)
			}
		})
	}
}
