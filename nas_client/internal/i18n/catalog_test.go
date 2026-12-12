package i18n

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCatalogParity(t *testing.T) {
	for lang, table := range catalogs {
		b, err := files.Open("catalog/" + lang + "/cli.json")
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		dec := json.NewDecoder(b)
		if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
			t.Fatalf("invalid %s catalog", lang)
		}
		seen := make(map[string]bool)
		for dec.More() {
			k, err := dec.Token()
			if err != nil {
				t.Fatal(err)
			}
			key := k.(string)
			var value string
			if err := dec.Decode(&value); err != nil || strings.TrimSpace(value) == "" || seen[key] || catalogs["en"][key] == "" {
				t.Fatalf("%s: invalid, duplicate or unexpected key %s", lang, key)
			}
			seen[key] = true
		}
		for k := range catalogs["en"] {
			if table[k] == "" {
				t.Errorf("%s: missing %s", lang, k)
			}
		}
	}
}

func TestLanguageSelection(t *testing.T) {
	t.Setenv("RAG_LANGUAGE", "")
	t.Setenv("LC_ALL", "zh_CN.UTF-8")
	if display, header, valid := Select(nil, ""); display != "zh-Hans" || header != "" || !valid {
		t.Fatal("a system locale should not override the account's preference")
	}
	t.Setenv("RAG_LANGUAGE", "zh-TW")
	if display, header, valid := Select(nil, "en"); display != "zh-Hant" || header != display || !valid {
		t.Fatal("explicit environment preference must override the file")
	}
	if display, header, valid := Select([]string{"zh-Hant-CN", "en-GB"}, "zh-CN"); display != "en" || header != display || !valid {
		t.Fatal("last valid flag should win")
	}
	if _, _, valid := Select([]string{"", "en"}, ""); valid {
		t.Fatal("invalid language was hidden by a later flag")
	}
	if lang, ok := Canonical("zh-cmn-Hans-TW"); !ok || lang != "zh-Hans" {
		t.Fatal("script should precede region")
	}
}
