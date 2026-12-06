//go:build linux

package storage

import (
	"context"
)

// CheckBackupDestination validates a custom image directory before issuing the
// operator a job ID. The worker opens and checks it again before staging.
func (c Catalog) CheckBackupDestination(ctx context.Context, dest string) error {
	r, err := openBackupRegistry(ctx, c)
	if err != nil {
		return err
	}
	defer r.Close()
	dir, err := r.imageDir(dest)
	if err != nil {
		return err
	}
	return dir.Close()
}
