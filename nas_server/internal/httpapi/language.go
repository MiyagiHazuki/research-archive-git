package httpapi

import (
	"encoding/json"
	"net/http"

	"rag.local/nas/internal/i18n"
)

// withAccountLanguage resolves the language of one request from its
// Accept-Language fields and the stored preference of its authenticated
// account, and keeps only the resolved catalog identifier in the request
// context. The header itself is neither retained nor logged.
func withAccountLanguage(r *http.Request, language string) *http.Request {
	return r.WithContext(i18n.WithLanguage(r.Context(), i18n.HeaderLanguage(r.Header.Values("Accept-Language"), language)))
}

// negotiated marks a JSON answer as text in lang: Content-Language names it
// and Vary tells caches the header selected it. Headers already set by the
// handler are left alone.
func negotiated(h http.Header, lang string) {
	h.Add("Vary", "Accept-Language")
	h.Set("Content-Language", lang)
}

// preauthError answers the refusals made before any token is looked up, so
// only the header decides the language: a retryable 503 after Retry-After.
func preauthError(w http.ResponseWriter, r *http.Request, code, key string) {
	lang := i18n.HeaderLanguage(r.Header.Values("Accept-Language"), "")
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Retry-After", "1")
	negotiated(w.Header(), lang)
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(errorBody{Code: code, Message: i18n.Text(lang, key), Retryable: true, Details: map[string]any{}})
}
