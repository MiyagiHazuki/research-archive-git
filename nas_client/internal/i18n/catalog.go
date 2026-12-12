package i18n

import (
	"embed"
	"encoding/json"
)

//go:embed catalog/*/cli.json
var files embed.FS

var catalogs = load()

func load() map[string]map[string]string {
	tables := make(map[string]map[string]string)
	for _, lang := range []string{"en", "zh-Hant", "zh-Hans"} {
		b, err := files.ReadFile("catalog/" + lang + "/cli.json")
		var table map[string]string
		if err != nil || json.Unmarshal(b, &table) != nil {
			panic("i18n: invalid embedded catalog for " + lang)
		}
		tables[lang] = table
	}
	return tables
}

func Text(lang, key string) string {
	if s := catalogs[lang][key]; s != "" {
		return s
	}
	if s := catalogs["en"][key]; s != "" {
		return s
	}
	return catalogs["en"]["error.runtime"]
}
