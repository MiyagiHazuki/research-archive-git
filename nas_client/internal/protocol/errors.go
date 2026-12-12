package protocol

import (
	"encoding/json"
	"strconv"
)

// APIError preserves an API refusal, including the exact JSON details and
// Retry-After header. Treat all server-supplied fields as untrusted data.
type APIError struct {
	Status     int             `json:"-"`
	Code       string          `json:"code"`
	Message    string          `json:"message"`
	Retryable  bool            `json:"retryable"`
	Details    json.RawMessage `json:"details"`
	RetryAfter string          `json:"-"`
}

// Error deliberately excludes all text the server could have echoed.
func (e *APIError) Error() string {
	return "remote API returned HTTP " + strconv.Itoa(e.Status)
}
