package config

import (
	"crypto/x509"
	"regexp"
)

const (
	tokenSize = len("rag1~") + 43
	maxCASize = 1 << 20
)

var tokenFormat = regexp.MustCompile(`^rag1~[A-Za-z0-9_-]{43}(\r?\n)?$`)

// Credentials reads only this remote's bearer and optional PEM trust roots.
// A nil pool on success selects system trust. Errors return no credentials.
func (r Remote) Credentials() (string, *x509.CertPool, error) {
	data, err := readFile(r.TokenFile, int64(tokenSize+2), true)
	if err != nil || !tokenFormat.Match(data) {
		return "", nil, ErrToken
	}
	var pool *x509.CertPool
	if r.CAFile != "" {
		pem, err := readFile(r.CAFile, maxCASize, false)
		if err != nil {
			return "", nil, ErrCA
		}
		pool = x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return "", nil, ErrCA
		}
	}
	return string(data[:tokenSize]), pool, nil
}
