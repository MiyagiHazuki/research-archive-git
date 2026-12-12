//go:build linux

package storage

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
)

func memoryPragma(t *testing.T, ctx context.Context, q rowQuerier, name string) int64 {
	t.Helper()
	var n int64
	if err := q.QueryRowContext(ctx, "PRAGMA "+name).Scan(&n); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return n
}

// The hard heap limit can only be lowered via SQL. Run each case in its own
// process so the test suite keeps its original SQLite allocation policy.
func TestLimitSQLiteMemory(t *testing.T) {
	const child = "RAG_TEST_SQLITE_HEAP"
	if os.Getenv(child) == "" {
		for _, scenario := range []string{"default", "stricter"} {
			t.Run(scenario, func(t *testing.T) {
				cmd := exec.Command(os.Args[0], "-test.run=^TestLimitSQLiteMemory$", "-test.timeout=10s")
				cmd.Env = append(os.Environ(), child+"="+scenario)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("heap test: %v\n%s", err, out)
				}
			})
		}
		return
	}
	ctx := context.Background()
	// Read through an independent driver and fresh handles after bootstrap closes.
	probe, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	probe.SetMaxIdleConns(0)
	var hard, soft int64 = 96 << 20, 48 << 20
	if os.Getenv(child) == "stricter" {
		hard, soft = 32<<20, 16<<20
		if _, err := probe.ExecContext(ctx, "PRAGMA hard_heap_limit=33554432; PRAGMA soft_heap_limit=16777216"); err != nil {
			t.Fatal(err)
		}
	}
	if err := LimitSQLiteMemory(ctx); err != nil {
		t.Fatal(err)
	}
	if got := memoryPragma(t, ctx, probe, "hard_heap_limit"); got != hard {
		t.Fatalf("hard heap limit = %d, want %d", got, hard)
	}
	if got := memoryPragma(t, ctx, probe, "soft_heap_limit"); got != soft {
		t.Fatalf("soft heap limit = %d, want %d", got, soft)
	}
	// SQLite must reject the allocation before materializing the blob.
	var size int64
	err = probe.QueryRowContext(ctx, "SELECT length(randomblob(?))", hard+1).Scan(&size)
	var se sqlite3.Error
	if !errors.As(err, &se) || se.Code != sqlite3.ErrNomem {
		t.Fatalf("allocation above hard limit: %v", err)
	}
}

func checkSQLiteMemory(t *testing.T, ctx context.Context, db *sql.DB, mode string) {
	t.Helper()
	wantOpen := 1
	if mode == "registry" {
		wantOpen = 2
	}
	if got := db.Stats().MaxOpenConnections; got != wantOpen {
		t.Errorf("pool size = %d, want %d", got, wantOpen)
	}
	check := func() {
		t.Helper()
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		for name, want := range map[string]int64{"cache_size": -2048, "mmap_size": 0, "temp_store": 1} {
			if got := memoryPragma(t, ctx, conn, name); got != want {
				t.Errorf("%s = %d, want %d", name, got, want)
			}
		}
		if memoryPragma(t, ctx, conn, "cache_spill") <= 0 {
			t.Error("cache spill disabled")
		}
		switch mode {
		case "readonly", "immutable":
			if mode == "immutable" && memoryPragma(t, ctx, conn, "query_only") != 1 {
				t.Error("immutable image lost query_only")
			}
			_, err := conn.ExecContext(ctx, "CREATE TABLE forbidden(id INTEGER)")
			var se sqlite3.Error
			if !errors.As(err, &se) || se.Code != sqlite3.ErrReadonly {
				t.Fatalf("write on %s: %v", mode, err)
			}
		default:
			var journal string
			if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journal); err != nil || journal != "wal" || memoryPragma(t, ctx, conn, "synchronous") != 2 {
				t.Fatalf("lost WAL/FULL: journal=%q err=%v", journal, err)
			}
			if mode != "audit" && memoryPragma(t, ctx, conn, "foreign_keys") != 1 {
				t.Error("foreign keys disabled")
			}
		}
	}
	check()
	db.SetMaxIdleConns(0) // discard the original physical connection
	check()
}

func TestSQLiteMemoryConnections(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dir := t.TempDir()
	s, err := Open(ctx, filepath.Join(dir, "live #1?.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if memoryPragma(t, ctx, s.db, "hard_heap_limit") != 0 || memoryPragma(t, ctx, s.db, "soft_heap_limit") != 0 {
		t.Fatal("opening storage changed process-wide heap limits")
	}
	if err := s.openRestoreAudit(ctx); err != nil {
		t.Fatal(err)
	}
	stage, err := openStage(filepath.Join(dir, "stage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Close()
	ro, err := openReadonly(s.path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	reader, err := ro.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	imagePath := filepath.Join(dir, "image.sqlite")
	if err := prepareFile(imagePath); err != nil {
		t.Fatal(err)
	}
	err = writeImage(ctx, imagePath, reader, nil)
	reader.Close()
	if err != nil {
		t.Fatal(err)
	}
	image, err := openImmutableImage(imagePath)
	if err != nil {
		t.Fatal(err)
	}
	defer image.Close()
	if err := checkNewImage(ctx, image); err != nil {
		t.Fatal(err)
	}
	for mode, db := range map[string]*sql.DB{"live": s.db, "audit": s.auditJournal, "stage": stage, "readonly": ro, "immutable": image} {
		t.Run(mode, func(t *testing.T) { checkSQLiteMemory(t, ctx, db, mode) })
	}
	if lines, violations, err := s.integrityCheck(ctx); err != nil || len(lines) != 1 || lines[0] != "ok" || violations != 0 {
		t.Fatalf("doctor integrity: lines=%v violations=%d err=%v", lines, violations, err)
	}
}

func TestSQLiteMemoryRegistry(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "live.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	root, id := t.TempDir(), strings.Repeat("1", 32)
	if err := os.WriteFile(filepath.Join(root, VolumeMarker), []byte(id), 0600); err != nil {
		t.Fatal(err)
	}
	v, err := OpenVolume(root, id)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	if err := s.BindVolume(ctx, v); err != nil {
		t.Fatal(err)
	}
	r, err := OpenBackupRegistry(ctx, Catalog{Store: s, Volume: v})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	checkSQLiteMemory(t, ctx, r.db, "registry")

	// A callback can read the last committed state while Record owns a writer.
	// Aborting the producer must roll back the pending entry.
	abort := errors.New("stop producing references")
	e := RegistryEntry{ID: id, CreatedNS: 1, Bytes: 1, SHA256: strings.Repeat("2", 64)}
	err = r.recordChecked(ctx, e, func(func(string, string, int64) error) error {
		pending, err := r.Pending(ctx)
		if err != nil {
			return err
		}
		if len(pending) != 0 {
			return errors.New("reader saw an uncommitted registry entry")
		}
		return abort
	})
	if !errors.Is(err, abort) {
		t.Fatalf("nested registry read: %v", err)
	}
	if pending, err := r.Pending(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("registry rollback: pending=%d err=%v", len(pending), err)
	}
}
