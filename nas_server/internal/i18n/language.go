package i18n

import (
	"regexp"
	"strings"
)

// Parse only BCP 47 tags whose primary language and script we can render.
// Variants and extensions are validated even if irrelevant to the catalog.
var supportedTag = regexp.MustCompile(`^([a-z]{2,3})(?:-([a-z]{3}))?(?:-([a-z]{4}))?(?:-([a-z]{2}|[0-9]{3}))?((?:-(?:[a-z0-9]{5,8}|[0-9][a-z0-9]{3}))*)((?:-[0-9a-wy-z](?:-[a-z0-9]{2,8})+)*)(?:-x(?:-[a-z0-9]{1,8})+)?$`)

func Canonical(value string) (string, bool) {
	if len(value) > 255 {
		return "", false
	}
	for i := range len(value) {
		if value[i] >= 128 {
			return "", false
		}
	}
	tag := strings.ToLower(value)
	// Grandfathered tags are complete tags (RFC 5646 §2.2.8).
	switch tag {
	case "en-gb-oed":
		return "en", true
	case "zh-guoyu", "zh-hakka", "zh-min", "zh-min-nan", "zh-xiang":
		return "zh-Hant", true
	}
	m := supportedTag.FindStringSubmatch(tag)
	if m == nil {
		return "", false
	}
	primary, extlang, script, region := m[1], m[2], m[3], m[4]
	if extlang != "" && (primary != "zh" || !chineseExtlang(extlang)) {
		return "", false
	}
	// The registry's preferred primary (cmn-Hans) and its equivalent
	// extended form (zh-cmn-Hans) select the same display catalog.
	if chineseExtlang(primary) {
		primary = "zh"
	}
	if primary != "en" && primary != "zh" {
		return "", false
	}
	seen := map[string]bool{}
	for group := 5; group <= 6; group++ {
		for _, s := range strings.Split(m[group], "-") {
			if s == "" || group == 6 && len(s) != 1 {
				continue
			}
			if seen[s] {
				return "", false
			}
			seen[s] = true
		}
	}
	if primary == "en" {
		if script != "" && script != "latn" {
			return "", false
		}
		return "en", true
	}
	switch script {
	case "hant":
		return "zh-Hant", true
	case "hans":
		return "zh-Hans", true
	case "":
		if region == "cn" || region == "sg" {
			return "zh-Hans", true
		}
		return "zh-Hant", true
	default:
		return "", false
	}
}

// Chinese extlangs and their preferred primary subtags, from the IANA
// Language Subtag Registry (File-Date 2026-11-18), Type: extlang, Prefix: zh.
// The static set keeps locale resolution offline and independent of user input.
func chineseExtlang(subtag string) bool {
	switch subtag {
	case "cdo", "cjy", "cmn", "cnp", "cpx", "csp", "czh", "czo", "gan",
		"hak", "hnm", "hsn", "luh", "lzh", "mnp", "nan", "sjc", "wuu", "yue":
		return true
	}
	return false
}

func SystemLocale(value string) (string, bool) {
	if i := strings.IndexAny(value, ".@"); i >= 0 {
		value = value[:i]
	}
	if value == "C" || value == "POSIX" {
		return "en", true
	}
	return Canonical(strings.ReplaceAll(value, "_", "-"))
}

// Negotiate resolves one request. An explicit range takes precedence over
// the wildcard for its language. An explicit zero excludes that catalog,
// even if a different alias for it also appears with positive quality.
func Negotiate(header, account string) string {
	return HeaderLanguage([]string{header}, account)
}

// HeaderLanguage scans all field values accepted by the HTTP transport in
// wire order. Only the three supported catalogs and '*' need to be retained.
func HeaderLanguage(fields []string, account string) string {
	preferred, ok := Canonical(account)
	if !ok {
		preferred = "en"
	}
	ranges := make(map[string]preference, 4)
	pos := 0
	for _, field := range fields {
		pos = collectRanges(field, ranges, pos)
	}
	if len(ranges) == 0 {
		return preferred
	}
	fallback := [...]string{preferred, "en", "zh-Hant", "zh-Hans"}
	best := preference{q: -1}
	selected, available := "", ""
	for _, lang := range fallback {
		p, matched := ranges[lang]
		if !matched {
			p, matched = ranges["*"]
		}
		if matched && p.q == 0 {
			continue
		}
		if available == "" {
			available = lang
		}
		if matched && (p.q > best.q || p.q == best.q && p.pos < best.pos) {
			selected, best = lang, p
		}
	}
	if selected != "" {
		return selected
	}
	if available != "" {
		return available
	}
	return preferred // all catalogs excluded: ignore the header
}

type preference struct{ q, pos int }

// At most four keys can enter the map: the supported tags and the wildcard.
// A repeated positive range uses the best weight and its original position.
func collectRanges(header string, ranges map[string]preference, pos int) int {
	for ; header != ""; pos++ {
		var item string
		item, header, _ = strings.Cut(header, ",")
		tag, attr, hasQ := strings.Cut(item, ";")
		tag = strings.Trim(tag, " \t")
		if tag != "*" {
			var ok bool
			if tag, ok = Canonical(tag); !ok {
				continue
			}
		}
		q := 1000
		if hasQ {
			// RFC 9110 §12.4.2: OWS ";" OWS "q=" qvalue. Only SP
			// and HTAB are whitespace; q, '=' and the value are adjacent.
			attr = strings.Trim(attr, " \t")
			if len(attr) < 3 || attr[0] != 'q' && attr[0] != 'Q' || attr[1] != '=' {
				continue
			}
			if q = quality(attr[2:]); q < 0 {
				continue
			}
		}
		old, exists := ranges[tag]
		if !exists || q == 0 || old.q != 0 && q > old.q {
			ranges[tag] = preference{q: q, pos: pos}
		}
	}
	return pos
}

// HTTP qvalue has at most three decimals; a malformed preference is ignored.
func quality(s string) int {
	if s == "" || s[0] != '0' && s[0] != '1' {
		return -1
	}
	v := int(s[0]-'0') * 1000
	if len(s) == 1 {
		return v
	}
	if s[1] != '.' || len(s) > 5 {
		return -1
	}
	factor := 100
	for i := 2; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' || s[0] == '1' && s[i] != '0' {
			return -1
		}
		v += int(s[i]-'0') * factor
		factor /= 10
	}
	return v
}
