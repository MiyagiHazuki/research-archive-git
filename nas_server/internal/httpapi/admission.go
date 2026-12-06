package httpapi

import (
	"context"
	"net/http"
)

// requestGate is shared with local administration and the expiry worker;
// acquire it before the remote handler looks up a token or reads a body.
type requestGate interface {
	Enter(context.Context, bool) (context.Context, func(), bool)
}

func WithAdmission(g requestGate, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, leave, ok := g.Enter(r.Context(), true)
		if !ok {
			preauthError(w, r, "maintenance", "remote.error.maintenance")
			return
		}
		defer leave()
		joined := make(chan struct{})
		rc := http.NewResponseController(w)
		stop := context.AfterFunc(ctx, func() { defer close(joined); interruptIO(r, rc, true, true) })
		defer func() {
			if !stop() {
				<-joined
			}
		}()
		h.ServeHTTP(w, r.WithContext(ctx))
	})
}
