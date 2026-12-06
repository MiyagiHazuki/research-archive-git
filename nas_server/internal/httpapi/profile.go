package httpapi

import (
	"errors"
	"net/http"

	"rag.local/nas/internal/auth"
	"rag.local/nas/internal/i18n"
)

var profileLanguageRoute = endpoint{name: "me.language", methods: []string{http.MethodGet, http.MethodPut}, handle: (*handler).profileLanguage}

type profileView struct {
	Language *string `json:"language"`
}

func (h *handler) profileLanguage(w http.ResponseWriter, r *http.Request, g auth.Grant, _ []string) {
	if !h.requireScope(w, r, g, auth.LanguageScope) {
		return
	}
	// The authenticated grant selects the only account this request can address.
	if r.URL.RawQuery != "" {
		h.fail(w, r, invalidArgument("remote.error.invalid_query", map[string]any{"reason": "unexpected_parameter"}))
		return
	}
	var view profileView
	if r.Method == http.MethodGet {
		if r.ContentLength != 0 {
			h.fail(w, r, invalidBody(map[string]any{"reason": "unexpected_body"}))
			return
		}
		if g.Language != "" {
			view.Language = &g.Language
		}
	} else {
		// readPushBody checks presence separately from decoding JSON null.
		if bad := readPushBody(w, r, []bodyField{{"language", &view.Language}}); bad != nil {
			h.fail(w, r, bad)
			return
		}
		var value string
		if view.Language != nil {
			var ok bool
			if value, ok = i18n.Canonical(*view.Language); !ok {
				h.fail(w, r, invalidArgument("remote.error.unsupported_language", map[string]any{"field": "language", "reason": "unsupported_language"}))
				return
			}
			view.Language = &value
		}
		if err := h.store.SetAccountLanguage(r.Context(), g, value); err != nil {
			if errors.Is(err, auth.ErrCredential) {
				h.unauthorized(w, r)
			} else {
				h.internalError(w, r, err)
			}
			return
		}
	}
	h.respond(w, r, http.StatusOK, view)
}
