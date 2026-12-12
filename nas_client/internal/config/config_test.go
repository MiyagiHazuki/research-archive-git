package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFixture(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadAndSelect(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "client.toml")
	absolute := filepath.Join(dir, "other.token")
	writeFixture(t, path, fmt.Sprintf(`
language = 'fr-CA'
default_remote = 'office'
[remotes.office]
url = 'https://example.org:8443/'
token_file = 'private/office'
ca_file = 'roots.pem'
[remotes."Nas-2.home"]
url = 'https://[::1]'
token_file = '%s'
`, absolute))
	// Neither the token files nor the CA exist at load or selection time.
	cfg, err := Load(path)
	if err != nil || cfg.Language != "fr-CA" || cfg.DefaultRemote != "office" || len(cfg.Remotes) != 2 {
		t.Fatal("failed to load the two configured remotes")
	}
	office := Remote{URL: "https://example.org:8443", TokenFile: filepath.Join(dir, "private", "office"), CAFile: filepath.Join(dir, "roots.pem")}
	home := Remote{URL: "https://[::1]", TokenFile: absolute}
	if r, err := cfg.Select(""); err != nil || r != office {
		t.Fatal("default remote or relative paths lost")
	}
	if r, err := cfg.Select("Nas-2.home"); err != nil || r != home {
		t.Fatal("explicit selection did not keep the origin and its files together")
	}
	if _, err := cfg.Select("missing"); !errors.Is(err, ErrRemote) {
		t.Fatal("unknown name fell back to default")
	}
	cfg.DefaultRemote = ""
	if _, err := cfg.Select(""); !errors.Is(err, ErrRemote) {
		t.Fatal("ambiguous selection must fail")
	}
	delete(cfg.Remotes, "office")
	if r, err := cfg.Select(""); err != nil || r != home {
		t.Fatal("sole remote was not selected")
	}
	if _, err := (Config{}).Select(""); !errors.Is(err, ErrRemote) {
		t.Fatal("empty configuration should have no remote")
	}
}

func TestConfigLimitAndMissingPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	for _, p := range []string{dir, path} {
		if _, err := Load(p); !errors.Is(err, ErrConfig) {
			t.Fatal("expected a configuration error for directory or missing explicit file")
		}
	}
	valid := strings.Repeat("#", maxConfigSize)
	writeFixture(t, path, valid)
	if _, err := Load(path); err != nil {
		t.Fatal("rejected valid configuration at size limit")
	}
	writeFixture(t, path, valid+"#")
	if _, err := Load(path); !errors.Is(err, ErrConfig) {
		t.Fatal("accepted oversized configuration")
	}
}

func TestRejectInvalidConfig(t *testing.T) {
	const remote = "[remotes.nas]\nurl='https://host'\ntoken_file='file'\n"
	path := filepath.Join(t.TempDir(), "config.toml")
	for name, doc := range map[string]string{
		"malformed":            "language = SECRET_MARKER",
		"invalid UTF-8":        "#\xff",
		"unknown":              "token='SECRET_MARKER'",
		"case alias":           "Language='en'",
		"duplicate":            "language='en'\nlanguage='fr'",
		"language syntax":      "language='en, zh'",
		"language type":        "language=1",
		"timeout type":         "timeout=60",
		"timeout unit":         "timeout='60'",
		"timeout zero":         "timeout='0s'",
		"timeout negative":     "timeout='-1h'",
		"timeout overflow":     "timeout='999999999h'",
		"invalid default":      "default_remote=''\n" + remote,
		"missing default":      "default_remote='other'\n" + remote,
		"empty name":           strings.Replace(remote, "nas", `""`, 1),
		"invalid name":         strings.Replace(remote, "nas", `"../nas"`, 1),
		"long name":            strings.Replace(remote, "nas", strings.Repeat("n", 65), 1),
		"wrong remotes type":   "remotes=[]",
		"wrong remote type":    "remotes.nas='host'",
		"unknown nested field": remote + "token='SECRET_MARKER'",
		"password":             remote + "password='SECRET_MARKER'",
		"invalid account":      remote + "account='../alice'",
		"invalid scopes":       remote + "scopes='admin'",
		"duplicate scope":      remote + "scopes='repo:read,repo:read'",
		"invalid expiry":       remote + "expires_at='not a date'",
		"remote case alias":    strings.Replace(remote, "url=", "URL=", 1),
		"missing token":        "[remotes.nas]\nurl='https://host'",
		"missing URL":          "[remotes.nas]\ntoken_file='file'",
		"empty token path":     strings.Replace(remote, "'file'", "' '", 1),
		"empty CA path":        remote + "ca_file=''",
		"invalid path":         remote + `ca_file="bad\u0000path"`,
		"wrong field type":     remote + "ca_file=true",
		"nested table":         remote + "[remotes.nas.tls]",
	} {
		t.Run(name, func(t *testing.T) {
			writeFixture(t, path, doc)
			cfg, err := Load(path)
			if !errors.Is(err, ErrConfig) || strings.Contains(err.Error(), "SECRET_MARKER") || cfg.Remotes != nil {
				t.Fatal("expected a redacted configuration error and no partial remotes")
			}
		})
	}
}
