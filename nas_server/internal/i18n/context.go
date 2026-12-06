package i18n

import "context"

type languageKey struct{}

// WithLanguage carries only a supported catalog identifier to the code
// rendering this request. No user-supplied header is retained.
func WithLanguage(ctx context.Context, lang string) context.Context {
	switch lang {
	case "en", "zh-Hant", "zh-Hans":
	default:
		lang = "en"
	}
	return context.WithValue(ctx, languageKey{}, lang)
}

// FromContext defaults to English for direct service calls without a reader.
func FromContext(ctx context.Context) string {
	if lang, ok := ctx.Value(languageKey{}).(string); ok {
		return lang
	}
	return "en"
}
