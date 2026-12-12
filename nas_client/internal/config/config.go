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
	Language      string
	DefaultRemote string
	Remotes       map[string]Remote
}

// Remote keeps one HTTPS origin and its credential sources together.
type Remote struct {
	URL       string
	TokenFile string
	CAFile    string
}

// Load resolves file references without opening any credentials. With no path,
// a missing per-user configuration is equivalent to an empty configuration.
func Load(path string) (Config, error) {
	implicit := path == ""
	if implicit {
		dir, err := os.UserConfigDir()
		if err != nil {
			return Config{}, ErrConfig
		}
		path = filepath.Join(dir, "rag", "config.toml")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return Config{}, ErrConfig
	}
	data, err := readFile(path, maxConfigSize, false)
	if implicit && errors.Is(err, fs.ErrNotExist) {
		return Config{}, nil
	}
	if err != nil || !utf8.Valid(data) {
		return Config{}, ErrConfig
	}

	// TOML keys are case-sensitive; decoding directly into structs would also
	// accept case-insensitive aliases for fields such as token_file.
	var doc map[string]any
	if toml.Unmarshal(data, &doc) != nil {
		return Config{}, ErrConfig
	}
	var cfg Config
	for key, value := range doc {
		switch key {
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

// Select uses the explicit name, then the configured default, then a sole
// remote. An unknown explicit name never falls back to another origin.
func (c Config) Select(name string) (Remote, error) {
	if name == "" {
		name = c.DefaultRemote
	}
	if name == "" && len(c.Remotes) == 1 {
		for _, r := range c.Remotes {
			return r, nil
		}
	}
	if r, ok := c.Remotes[name]; ok {
		return r, nil
	}
	return Remote{}, ErrRemote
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
