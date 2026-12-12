//go:build !linux

package config

import (
	"io/fs"
	"os"
)

func privateDir(os.FileInfo) bool { return false }

func openRegular(path string, private bool) (*os.File, error) {
	// Token ownership and no-follow guarantees require platform-specific support.
	if private {
		return nil, ErrToken
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fs.ErrInvalid
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, fs.ErrInvalid
	}
	return f, nil
}
