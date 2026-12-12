package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"rag.local/nas/internal/admin"
	"rag.local/nas/internal/storage"
	"rag.local/nas/pkg/adminapi"
)

// The replacement DB already contains the terminal job record when cutover
// returns. Remote admission is still closed while staging resources unwind.
func TestRestoreStatusAfterCutover(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, err := storage.Open(ctx, filepath.Join(t.TempDir(), "metadata.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	job := adminapi.Job{ID: strings.Repeat("a", 32), Action: admin.ActionBackupRestore, State: admin.JobRunning, StartedNS: time.Now().UnixNano()}
	if err := s.AdmitJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	m := newMaintenance(storage.Catalog{Store: s}, "", 0, 1<<20, time.Hour)
	inspect := func(want string) {
		t.Helper()
		v, err := m.Maintain(ctx, "job.inspect", adminapi.MaintenanceRequest{Job: job.ID})
		if err != nil || v.(adminapi.Job).State != want {
			t.Fatalf("job during restore: %v, %v; want %s", v, err, want)
		}
	}
	err = m.exclusiveRestore(ctx, func(ctx context.Context) error {
		if err := m.catalog.RestoreControls(ctx, func() error {
			return s.FinishJob(ctx, job.ID, admin.JobDone, adminapi.MaintenanceProgress{}, "", time.Now().UnixNano())
		}); err != nil {
			return err
		}
		if !m.status().Maintenance {
			t.Fatal("lost exclusive admission during cleanup")
		}
		inspect(admin.JobRunning)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if m.status().Maintenance {
		t.Fatal("restore still blocks traffic")
	}
	inspect(admin.JobDone)
}
