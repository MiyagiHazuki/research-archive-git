package httpapi

import (
	"context"
	"net/http"
	"time"
)

// A manifest part may expand to 131,072 references, in addition to the
// 8 MiB raw body, decoder scratch and canonical payloads. Share two slots
// across all users and both upload and download directions. Ordinary Block
// streams, HEAD and lease renewal keep the listener's regular request limit.
const (
	maxSnapshotWork = 2
	// At most 1 MiB of small wire bodies across all 16 request slots.
	smallPartBytes = 64 << 10
)

func needsSnapshotSlot(ep *endpoint, length int64) bool {
	switch ep {
	case &stagePartRoute:
		return length < 0 || length > smallPartBytes
	case &reservePushRoute, &finalizeRoute, &pullManifest, &historyList, &historyRestore:
		return true
	default:
		return false
	}
}

func (h *handler) admitSnapshot(w http.ResponseWriter, r *http.Request) bool {
	select {
	case h.snapshots <- struct{}{}:
		return true
	default:
	}
	// Absorb brief overlaps of small pages. The listener bounds waiters and
	// no waiting request has borrowed a storage connection or read its body.
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case h.snapshots <- struct{}{}:
		return true
	case <-r.Context().Done():
		return false
	case <-timer.C:
		preauthError(w, r, codeBusy, "remote.error.concurrent_limit")
		return false
	}
}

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
