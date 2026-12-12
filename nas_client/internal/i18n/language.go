// Package i18n selects the local UI language independently of the account's
// server-side preference. Machine-readable output never uses translated keys.
package i18n

import (
	"os"
	"regexp"
	"strings"
)

// Match display languages, including common region and script aliases. Only
// the canonical tag is sent to the server; system locale suffixes are local.
var displayTag = regexp.MustCompile(`^(en|zh|cmn|yue)(?:-(cmn|yue))?(?:-(latn|hant|hans))?(?:-([a-z]{2}|[0-9]{3}))?$`)

func Canonical(tag string) (string, bool) {
	m := displayTag.FindStringSubmatch(strings.ToLower(tag))
	if m == nil || m[2] != "" && m[1] != "zh" {
		return "", false
	}
	if m[1] == "en" {
		return "en", m[3] == "" || m[3] == "latn"
	}
	switch m[3] {
	case "latn":
		return "", false
	case "hans":
		return "zh-Hans", true
	case "hant":
		return "zh-Hant", true
	}
	if m[4] == "cn" || m[4] == "sg" {
		return "zh-Hans", true
	}
	return "zh-Hant", true
}

func systemLanguage() string {
	for _, key := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		value := os.Getenv(key)
		if value == "" {
			continue
		}
		if i := strings.IndexAny(value, ".@"); i >= 0 {
			value = value[:i]
		}
		if value == "C" || value == "POSIX" {
			return "en"
		}
		if lang, ok := Canonical(strings.ReplaceAll(value, "_", "-")); ok {
			return lang
		}
		break
	}
	return "zh-Hant"
}

// Select returns a display language even on failure, so validation errors are
// localized. A system fallback alone must not override an account preference.
func Select(flags []string, saved string) (display, header string, valid bool) {
	display, valid = systemLanguage(), true
	for i, value := range append([]string{saved, os.Getenv("RAG_LANGUAGE")}, flags...) {
		if i < 2 && value == "" {
			continue
		}
		lang, ok := Canonical(value)
		if !ok {
			valid = false
			continue
		}
		display, header = lang, lang
	}
	return display, header, valid
}
