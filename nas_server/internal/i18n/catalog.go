// Package i18n renders product messages from immutable embedded catalogs. The
// caller supplies the language per command/request; users never select a path.
package i18n

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"regexp"
	"strings"
	"unicode/utf8"

	"rag.local/nas/internal/redact"
)

//go:embed catalog/*/*.json
var resources embed.FS

var locales = [...]string{"zh-Hant", "zh-Hans", "en"}
var parameter = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z_0-9]*$`)

type part struct {
	text     string
	argument bool
	guard    string // include if the named value is present (or absent when inverted)
	inverted bool
}
type message struct {
	parts  []part
	names  map[string]bool
	guards map[string]bool
}
type catalog map[string]map[string]message

// Templates accept {name} for data and {{ or }} for literal braces. Optional
// spans use {?name}...{/name} or {!name}...{/name}; their value is a bool or
// a string (present when nonempty). Spans do not nest. Their words, order
// and punctuation belong to the translator. Data is never parsed as markup.
func compile(s string) (message, error) {
	m := message{names: map[string]bool{}, guards: map[string]bool{}}
	guard, inverted := "", false
	emit := func(text string, argument bool) {
		m.parts = append(m.parts, part{text: text, argument: argument, guard: guard, inverted: inverted})
	}
	for len(s) > 0 {
		n := strings.IndexAny(s, "{}")
		if n < 0 {
			n = len(s)
		}
		if n > 0 {
			emit(s[:n], false)
			s = s[n:]
			continue
		}
		if len(s) >= 2 && s[1] == s[0] {
			emit(s[:1], false)
			s = s[2:]
			continue
		}
		end := strings.IndexByte(s, '}')
		if s[0] != '{' || end < 2 {
			return m, fmt.Errorf("invalid message placeholder")
		}
		name := s[1:end]
		s = s[end+1:]
		if op := name[0]; op == '?' || op == '!' || op == '/' {
			name = name[1:]
			if !parameter.MatchString(name) {
				return m, fmt.Errorf("invalid condition name")
			}
			if op == '/' {
				if guard != name {
					return m, fmt.Errorf("unmatched condition end")
				}
				guard, inverted = "", false
			} else {
				if guard != "" {
					return m, fmt.Errorf("nested condition")
				}
				guard, inverted = name, op == '!'
				m.guards[name], m.names[name] = true, true
			}
			continue
		}
		if !parameter.MatchString(name) {
			return m, fmt.Errorf("invalid message placeholder")
		}
		m.names[name] = true
		emit(name, true)
	}
	if guard != "" {
		return m, fmt.Errorf("unclosed condition")
	}
	return m, nil
}

// CheckResources validates a filesystem rooted at the three locale folders.
// The release check runs this parser, including duplicate detection, on the
// exact catalog files which go:embed will include in the binaries.
func CheckResources(fsys fs.FS) error { _, err := load(fsys); return err }
func load(fsys fs.FS) (catalog, error) {
	out := make(catalog, len(locales))
	for _, lang := range locales {
		table := map[string]message{}
		out[lang] = table
		paths, err := fs.Glob(fsys, lang+"/*.json")
		if err != nil {
			return nil, err
		}
		if len(paths) == 0 {
			return nil, fmt.Errorf("%s: empty catalog", lang)
		}
		for _, p := range paths {
			b, err := fs.ReadFile(fsys, p)
			if err != nil {
				return nil, err
			}
			if !utf8.Valid(b) {
				return nil, fmt.Errorf("%s: invalid UTF-8", p)
			}
			dec := json.NewDecoder(bytes.NewReader(b))
			t, err := dec.Token()
			if err != nil || t != json.Delim('{') {
				return nil, fmt.Errorf("%s: expected object", p)
			}
			for dec.More() {
				k, err := dec.Token()
				key, ok := k.(string)
				if err != nil || !ok || key == "" {
					return nil, fmt.Errorf("%s: invalid key", p)
				}
				if _, dup := table[key]; dup {
					return nil, fmt.Errorf("%s: duplicate key %s", p, key)
				}
				var value string
				if err := dec.Decode(&value); err != nil || value == "" {
					return nil, fmt.Errorf("%s: invalid message %s", p, key)
				}
				m, err := compile(value)
				if err != nil {
					return nil, fmt.Errorf("%s %s: %w", p, key, err)
				}
				table[key] = m
			}
			if t, err := dec.Token(); err != nil || t != json.Delim('}') {
				return nil, fmt.Errorf("%s: unclosed object", p)
			}
			if _, err := dec.Token(); err != io.EOF {
				return nil, fmt.Errorf("%s: trailing data", p)
			}
		}
	}
	en := out["en"]
	if len(en["common.unknown"].parts) == 0 || len(en["common.unknown"].names) > 0 {
		return nil, fmt.Errorf("missing or invalid common.unknown")
	}
	for _, lang := range locales {
		for key, m := range en {
			other, ok := out[lang][key]
			if !ok || !maps.Equal(m.names, other.names) || !maps.Equal(m.guards, other.guards) {
				return nil, fmt.Errorf("%s: missing or mismatched key %s", lang, key)
			}
		}
		for key := range out[lang] {
			if _, ok := en[key]; !ok {
				return nil, fmt.Errorf("en: missing key %s", key)
			}
		}
	}
	return out, nil
}

var bundled = func() catalog {
	dir, err := fs.Sub(resources, "catalog")
	if err != nil {
		panic(err)
	}
	data, err := load(dir)
	if err != nil {
		panic(err)
	}
	return data
}()

// Text renders one message. args are alternating parameter names and values.
// An unknown key or malformed invocation reveals neither internal errors nor data.
func Text(lang, key string, args ...any) string {
	table := bundled[lang]
	if table == nil {
		table = bundled["en"]
	}
	m, ok := table[key]
	if !ok {
		m = table["common.unknown"]
	}
	if len(args) == 0 && len(m.names) == 0 && len(m.parts) == 1 {
		return m.parts[0].text
	}
	params := map[string]any{}
	bad := len(args)%2 != 0
	for i := 0; i+1 < len(args); i += 2 {
		name, ok := args[i].(string)
		if !ok || !m.names[name] {
			bad = true
			break
		}
		if _, duplicate := params[name]; duplicate {
			bad = true
			break
		}
		// Permit plain display values only. In particular, do not invoke
		// Error or String on arbitrary service errors, or format raw bodies.
		switch v := args[i+1].(type) {
		case string:
			params[name] = redact.Bearer(v)
		case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
			params[name] = v
		default:
			bad = true
		}
	}
	present := make(map[string]bool, len(m.guards))
	for name := range m.guards {
		switch v := params[name].(type) {
		case bool:
			present[name] = v
		case string:
			present[name] = v != ""
		default:
			bad = true
		}
	}
	if bad || len(params) != len(m.names) {
		m = table["common.unknown"]
	}
	var out strings.Builder
	for _, p := range m.parts {
		if p.guard != "" && present[p.guard] == p.inverted {
			continue
		}
		if p.argument {
			fmt.Fprint(&out, params[p.text])
		} else {
			out.WriteString(p.text)
		}
	}
	return out.String()
}
