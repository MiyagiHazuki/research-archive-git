//go:build go1.24

package httpapi

import "net/http"

// Flow control bounds incoming DATA before a handler is admitted. Leave room
// for a refusal or a control request even when every handler slot is busy.
func boundHTTP2(srv *http.Server) {
	srv.HTTP2 = &http.HTTP2Config{
		MaxConcurrentStreams: 2 * concurrentRequests,
		MaxReadFrameSize:     16 << 10,
		// One small window per admitted request. Queued streams must not
		// exhaust the connection window and stall both active parsers.
		MaxReceiveBufferPerConnection: concurrentRequests * (64 << 10),
		MaxReceiveBufferPerStream:     64 << 10,
	}
}
