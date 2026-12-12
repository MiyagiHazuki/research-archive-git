//go:build linux && cgo

package state

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"rag.local/client/internal/protocol"
	"rag.local/nas/pkg/objectfmt"
)

func block(n byte) protocol.Descriptor {
	return protocol.Descriptor{ID: objectfmt.ID{n}, Kind: objectfmt.Block, Size: 32}
}

func stage(t *testing.T, s *Store, d protocol.Descriptor, path string) {
	t.Helper()
	must(t, s.Scan(context.Background(), func(w Writer) error {
		if err := w.Put(d, path, 17); err != nil {
			return err
		}
		return w.Path(path, d.ID)
	}))
}

func TestScanStreamAndRollback(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	s := openTest(t, filepath.Join(isolated(t), "tree"))
	b := block(0xf3)
	file := protocol.Descriptor{ID: objectfmt.ID{0, 1}, Kind: objectfmt.File, Size: 3, Payload: []byte{0, 1, 2}}
	stage(t, s, b, "first")
	must(t, s.Scan(ctx, func(w Writer) error {
		if err := w.Put(b, "second", 99); err != nil {
			return err
		}
		return w.Put(file, "", 0)
	}))
	stop := errors.New("scan stopped")
	err := s.Scan(ctx, func(w Writer) error {
		if err := w.Put(block(2), "lost", 0); err != nil {
			return err
		}
		if err := w.Path("lost", block(2).ID); err != nil {
			return err
		}
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatalf("scan callback error: %v", err)
	}
	d, path, off, err := s.Object(ctx, b.ID)
	must(t, err)
	if path != "first" || off != 17 || !reflect.DeepEqual(d, b) {
		t.Fatal("duplicate replaced the first block location")
	}
	var got []protocol.Descriptor
	body := []byte(" [\n  ]\n")
	must(t, s.Each(ctx, func(d protocol.Descriptor) error {
		got = append(got, d)
		return s.SavePart(ctx, len(got)-1, body)
	}))
	if !reflect.DeepEqual(got, []protocol.Descriptor{file, b}) {
		t.Fatal("expected two distinct, intact descriptors in ID order")
	}
	part, err := s.Part(ctx, 0)
	must(t, err)
	if !bytes.Equal(part, body) {
		t.Fatal("manifest bytes changed")
	}
	changes, err := s.Changes(ctx)
	must(t, err)
	if !reflect.DeepEqual(changes.Added, []string{"first"}) {
		t.Fatal("failed scan changed staged paths")
	}
	must(t, s.Reset(ctx))
	if _, err := s.Part(ctx, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("part after Reset: %v", err)
	}
	if _, _, _, err := s.Object(ctx, b.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("object after Reset: %v", err)
	}
}

func TestChangesAndAtomicPromotion(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(isolated(t), "tree")
	s := openTest(t, root)
	old, next := block(1), block(2)
	paths := func(id objectfmt.ID, names ...string) {
		t.Helper()
		must(t, s.Scan(ctx, func(w Writer) error {
			for _, name := range names {
				if err := w.Path(name, id); err != nil {
					return err
				}
			}
			return nil
		}))
	}
	stage(t, s, old, "removed")
	paths(old.ID, ".", "same", "dir/b", "dir/a", "gone")
	must(t, s.Save(ctx, "base", true))
	must(t, s.Reset(ctx))
	stage(t, s, next, "new")
	paths(next.ID, "dir/b", ".", "dir/a", "addition")
	paths(old.ID, "same")
	must(t, s.Save(ctx, "pending", false))
	// Fail the last statement, after the journal and path index updates.
	_, err := s.db.Exec(`CREATE TRIGGER fail_promote BEFORE INSERT ON base_blocks
		BEGIN SELECT RAISE(ABORT, 'injected failure'); END`)
	must(t, err)
	if err := s.Save(ctx, "committed", true); err == nil {
		t.Fatal("failed promotion succeeded")
	}
	must(t, s.Close())
	s = openTest(t, root)
	var record string
	must(t, s.Load(ctx, &record))
	path, off, err := s.BaseBlock(ctx, old.ID)
	must(t, err)
	if record != "pending" || path != "removed" || off != 17 {
		t.Fatal("failed promotion partially committed")
	}
	changes, err := s.Changes(ctx)
	must(t, err)
	data, err := json.Marshal(changes)
	must(t, err)
	if string(data) != `{"added":["addition","new"],"modified":["dir/a","dir/b"],"deleted":["gone","removed"],"truncated":false}` {
		t.Fatalf("changes: %s", data)
	}
	_, err = s.db.Exec("DROP TRIGGER fail_promote")
	must(t, err)
	must(t, s.Save(ctx, "committed", true))
	changes, err = s.Changes(ctx)
	must(t, err)
	if len(changes.Added)+len(changes.Deleted)+len(changes.Modified) != 0 {
		t.Fatal("promoted tree differs from staging")
	}
	if _, _, err := s.BaseBlock(ctx, old.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("obsolete baseline block: %v", err)
	}
	must(t, s.Reset(ctx))
	path, _, err = s.BaseBlock(ctx, next.ID)
	must(t, err)
	must(t, s.Load(ctx, &record))
	if record != "committed" || path != "new" {
		t.Fatal("Reset discarded committed state")
	}
}

func TestChangesBoundedAndRelative(t *testing.T) {
	ctx := context.Background()
	s := openTest(t, filepath.Join(isolated(t), "tree"))
	for _, bad := range []string{"", "../up", "/abs", "a/../b", "a\\b", "a\x00b"} {
		err := s.Scan(ctx, func(w Writer) error { return w.Path(bad, objectfmt.ID{}) })
		if !errors.Is(err, ErrUnsafe) {
			t.Fatalf("unsafe path: %v", err)
		}
	}
	must(t, s.Scan(ctx, func(w Writer) error {
		for i := maxChanges; i >= 0; i-- {
			if err := w.Path(fmt.Sprintf("%04d", i), objectfmt.ID{}); err != nil {
				return err
			}
		}
		return nil
	}))
	c, err := s.Changes(ctx)
	must(t, err)
	if !c.Truncated || len(c.Added) != maxChanges || c.Added[0] != "0000" {
		t.Fatal("did not retain a bounded sorted prefix")
	}
}

func TestCrashReopen(t *testing.T) {
	ctx := context.Background()
	if os.Getenv("RAG_TEST_CRASH") == "child" {
		s := openTest(t, filepath.Join(os.Getenv("HOME"), "tree"))
		stage(t, s, block(1), "base")
		must(t, s.Save(ctx, "base", true))
		must(t, s.Reset(ctx))
		stage(t, s, block(2), "pending")
		must(t, s.SavePart(ctx, 0, []byte("[]\n")))
		must(t, s.Save(ctx, "pending", false))
		must(t, s.Scan(ctx, func(w Writer) error {
			if err := w.Put(block(3), "interrupted", 0); err != nil {
				return err
			}
			os.Exit(73) // Simulate process loss inside a transaction, without Close.
			return nil
		}))
		t.Fatal("expected abrupt exit")
	}
	base := isolated(t)
	exe, err := os.Executable()
	must(t, err)
	cmd := exec.Command(exe, "-test.run=^TestCrashReopen$")
	cmd.Env = []string{"HOME=" + base, "XDG_STATE_HOME=" + filepath.Join(base, "state"), "RAG_TEST_CRASH=child"}
	var exit *exec.ExitError
	if err := cmd.Run(); !errors.As(err, &exit) || exit.ExitCode() != 73 {
		t.Fatalf("crash helper: %v", err)
	}
	s := openTest(t, filepath.Join(base, "tree"))
	var record string
	must(t, s.Load(ctx, &record))
	part, err := s.Part(ctx, 0)
	must(t, err)
	basePath, _, err := s.BaseBlock(ctx, block(1).ID)
	must(t, err)
	_, stagedPath, _, err := s.Object(ctx, block(2).ID)
	must(t, err)
	if record != "pending" || string(part) != "[]\n" || basePath != "base" || stagedPath != "pending" {
		t.Fatal("committed state lost after process exit")
	}
	if _, _, _, err := s.Object(ctx, block(3).ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("interrupted write visible: %v", err)
	}
}
