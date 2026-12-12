package protocol

import (
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var hostLabel = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

// ValidOrigin accepts just the TLS origin, never credentials or an API path.
// Configuration and the transport must agree before either binds a token.
func ValidOrigin(s string) bool {
	// Reject even empty query/fragment delimiters, escaped paths and IPv6 zones.
	if len(s) > 512 || strings.ContainsAny(s, "?#%") {
		return false
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Host == "" || (u.Path != "" && u.Path != "/") {
		return false
	}
	if strings.HasSuffix(u.Host, ":") {
		return false
	}
	if p := u.Port(); p != "" {
		port, err := strconv.ParseUint(p, 10, 16)
		if err != nil || port == 0 || len(p) > 5 {
			return false
		}
	}
	host := u.Hostname()
	if strings.HasPrefix(u.Host, "[") {
		addr, err := netip.ParseAddr(host)
		return err == nil && addr.Is6()
	}
	host = strings.TrimSuffix(host, ".")
	if len(host) > 253 {
		return false
	}
	if strings.Trim(host, "0123456789.") == "" {
		addr, err := netip.ParseAddr(host)
		return err == nil && addr.Is4()
	}
	for _, label := range strings.Split(host, ".") {
		if !hostLabel.MatchString(label) {
			return false
		}
	}
	return true
}
