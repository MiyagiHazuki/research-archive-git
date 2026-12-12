// Package config loads local client settings and credentials without network I/O.
package config

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
	"rag.local/client/internal/protocol"
)

const maxConfigSize = 64 << 10

// Return only these classifications: parser, URL and filesystem errors can
// contain arbitrary input, including accidentally pasted credentials.
var (
	ErrConfig = errors.New("invalid or unreadable configuration")
	ErrRemote = errors.New("unknown or ambiguous remote")
	ErrToken  = errors.New("invalid or inaccessible private token file")
	ErrCA     = errors.New("invalid or inaccessible CA bundle")
)

var (
	remoteName  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	languageTag = regexp.MustCompile(`^[A-Za-z]{1,8}([-_][A-Za-z0-9]{1,8})*$`)
)

type Config struct {
	Path          string
	Language      string
	DefaultRemote string
	Timeout       time.Duration
	Remotes       map[string]Remote
}

// Remote keeps one HTTPS origin and its credential sources together.
type Remote struct {
	URL       string
	TokenFile string
	CAFile    string

	// Optional local hints for the device owner. Only the server grants access.
	Account   string
	Scopes    string
	ExpiresAt string
}

// HomeDir is reserved for private NAS settings, never relative to a workspace.
func HomeDir() string {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return ""
	}
	return filepath.Join(home, ".rag_nas")
}

// A custom XDG_CONFIG_HOME isolates labs and other user profiles. A broken
// home profile must not silently switch the user to another server.
func defaultPath(home string) (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil || !filepath.IsAbs(dir) {
		return "", ErrConfig
	}
	if home != "" && (os.Getenv("XDG_CONFIG_HOME") == "" || filepath.Clean(dir) == filepath.Join(filepath.Dir(home), ".config")) {
		if _, err := os.Lstat(home); !errors.Is(err, fs.ErrNotExist) {
			return filepath.Join(home, "config.toml"), nil
		}
	}
	return filepath.Join(dir, "rag", "config.toml"), nil
}

// Load resolves file references without opening any credentials. With no path,
// a missing per-user configuration is equivalent to an empty configuration.
func Load(path string) (Config, error) {
	home := HomeDir()
	implicit := path == ""
	if implicit {
		var err error
		path, err = defaultPath(home)
		if err != nil {
			return Config{}, err
		}
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return Config{}, ErrConfig
	}
	private := home != "" && filepath.Dir(path) == home
	if private {
		info, err := os.Lstat(home)
		if err != nil || !privateDir(info) {
			return Config{}, ErrConfig
		}
	}
	data, err := readFile(path, maxConfigSize, private)
	if implicit && errors.Is(err, fs.ErrNotExist) {
		return Config{}, nil
	}
	if err != nil || !utf8.Valid(data) {
		return Config{}, ErrConfig
	}

	return parseConfig(data, path)
}

func parseConfig(data []byte, path string) (Config, error) {
	// TOML keys are case-sensitive; decoding directly into structs would also
	// accept case-insensitive aliases for fields such as token_file.
	var doc map[string]any
	if toml.Unmarshal(data, &doc) != nil {
		return Config{}, ErrConfig
	}
	cfg := Config{Path: path}
	for key, value := range doc {
		switch key {
		case "timeout":
			raw, _ := value.(string)
			duration, err := time.ParseDuration(raw)
			if err != nil || duration <= 0 {
				return Config{}, ErrConfig
			}
			cfg.Timeout = duration
		case "language":
			cfg.Language, _ = value.(string)
			if len(cfg.Language) > 255 || !languageTag.MatchString(cfg.Language) {
				return Config{}, ErrConfig
			}
		case "default_remote":
			cfg.DefaultRemote, _ = value.(string)
			if !remoteName.MatchString(cfg.DefaultRemote) {
				return Config{}, ErrConfig
			}
		case "remotes":
			entries, ok := value.(map[string]any)
			if !ok {
				return Config{}, ErrConfig
			}
			cfg.Remotes = make(map[string]Remote, len(entries))
			for name, entry := range entries {
				r, ok := parseRemote(entry, filepath.Dir(path))
				if !ok || !remoteName.MatchString(name) {
					return Config{}, ErrConfig
				}
				cfg.Remotes[name] = r
			}
		default:
			return Config{}, ErrConfig
		}
	}
	if _, ok := cfg.Remotes[cfg.DefaultRemote]; cfg.DefaultRemote != "" && !ok {
		return Config{}, ErrConfig
	}
	return cfg, nil
}

func parseRemote(entry any, dir string) (Remote, bool) {
	fields, ok := entry.(map[string]any)
	if !ok {
		return Remote{}, false
	}
	var r Remote
	for key, value := range fields {
		s, ok := value.(string)
		if !ok || strings.TrimSpace(s) == "" || strings.IndexFunc(s, unicode.IsControl) >= 0 {
			return Remote{}, false
		}
		switch key {
		case "url":
			if !protocol.ValidOrigin(s) {
				return Remote{}, false
			}
			r.URL = strings.TrimSuffix(s, "/")
		case "account":
			if !protocol.ValidName(s) {
				return Remote{}, false
			}
			r.Account = s
		case "scopes":
			if !validScopes(s) {
				return Remote{}, false
			}
			r.Scopes = s
		case "expires_at":
			if _, err := time.Parse(time.RFC3339, s); err != nil {
				return Remote{}, false
			}
			r.ExpiresAt = s
		case "token_file", "ca_file":
			if !filepath.IsAbs(s) {
				s = filepath.Join(dir, s)
			}
			if len(s) >= 4096 {
				return Remote{}, false
			}
			if key == "token_file" {
				r.TokenFile = s
			} else {
				r.CAFile = s
			}
		default:
			return Remote{}, false
		}
	}
	return r, r.URL != "" && r.TokenFile != ""
}

func validScopes(list string) bool {
	seen := make(map[string]bool)
	for _, scope := range strings.Split(list, ",") {
		if seen[scope] || (scope != "repo:read" && scope != "repo:write" && scope != "profile:language") {
			return false
		}
		seen[scope] = true
	}
	return true
}

// Resolve uses the explicit name, then the configured default, then a sole
// remote. An unknown explicit name never falls back to another origin.
func (c Config) Resolve(name string) (string, Remote, error) {
	if name == "" {
		name = c.DefaultRemote
	}
	if name == "" && len(c.Remotes) == 1 {
		for key, r := range c.Remotes {
			return key, r, nil
		}
	}
	if r, ok := c.Remotes[name]; ok {
		return name, r, nil
	}
	return "", Remote{}, ErrRemote
}

func (c Config) Select(name string) (Remote, error) {
	_, r, err := c.Resolve(name)
	return r, err
}

func readFile(path string, limit int64, private bool) ([]byte, error) {
	f, err := openRegular(path, private)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, fs.ErrInvalid
	}
	return data, nil
}
