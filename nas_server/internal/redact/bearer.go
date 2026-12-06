// Package redact masks issued NAS bearer credentials at display boundaries.
package redact

import (
	"regexp"
	"strings"
)

var issued = regexp.MustCompile(`rag1~[A-Za-z0-9_-]{43}`)

// Bearer preserves surrounding text such as paths. It is for presentation
// only: never use its result as a filesystem path or an authentication input.
func Bearer(s string) string {
	if !strings.Contains(s, "rag1~") {
		return s
	}
	return issued.ReplaceAllString(s, "[redacted]")
}
