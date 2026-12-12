//go:build !go1.24

package httpapi

import "net/http"

// Go 1.23 has no public HTTP/2 window settings. Request admission and the
// process budgets still apply on that toolchain.
func boundHTTP2(*http.Server) {}
