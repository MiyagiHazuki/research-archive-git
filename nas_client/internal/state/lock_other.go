//go:build !linux || !cgo

package state

import "fmt"

// Open requires Linux descriptor-relative access, flock and SQLite via cgo.
func Open(root string) (*Store, error) {
	return nil, fmt.Errorf("%w: local state requires Linux with cgo", ErrUnsafe)
}
