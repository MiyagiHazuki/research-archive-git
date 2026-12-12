//go:build linux && cgo

package acceptance_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"rag.local/client/internal/config"
	"rag.local/client/internal/protocol"
	"rag.local/client/internal/remote"
	"rag.local/nas/pkg/objectfmt"
)

// Sample the daemon only. The client, compilation and test fixture have
// separate address spaces. Linux records the peak even between samples.
func peakKiB(t *testing.T, pid int) int64 {
	t.Helper()
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		var kb int64
		if _, err := fmt.Sscanf(line, "VmHWM: %d kB", &kb); err == nil && kb > 0 {
			return kb
		}
	}
	t.Fatal("missing daemon VmHWM")
	return 0
}

// Two wide directories with distinct names, sharing the same empty File.
// The few descriptors conceal 20,000 references and nearly 8 MiB of JSON.
func wideManifest(t *testing.T) (objectfmt.ID, []byte, protocol.Seal) {
	t.Helper()
	var objects []protocol.Descriptor
	add := func(o objectfmt.Object) objectfmt.ID {
		payload, err := o.Encode()
		if err != nil {
			t.Fatal(err)
		}
		id, err := objectfmt.PayloadID(o.Kind(), payload)
		if err != nil {
			t.Fatal(err)
		}
		objects = append(objects, protocol.Descriptor{ID: id, Kind: o.Kind(), Size: int64(len(payload)), Payload: payload})
		return id
	}
	file := add(objectfmt.FileData{Mode: 0600})
	root := objectfmt.TreeData{Mode: 0700}
	for _, name := range []string{"a", "b"} {
		tree := objectfmt.TreeData{Mode: 0700}
		prefix := name + strings.Repeat("x", 249)
		for i := 0; i < 10000; i++ {
			tree.Entries = append(tree.Entries, objectfmt.TreeEntry{Name: fmt.Sprintf("%s%05d", prefix, i), Kind: objectfmt.File, ID: file})
		}
		root.Entries = append(root.Entries, objectfmt.TreeEntry{Name: name, Kind: objectfmt.Tree, ID: add(tree)})
	}
	target := add(objectfmt.CommitData{Author: "alice", Root: add(root), Time: 12345, Message: "wide tree"})
	body, err := json.Marshal(objects)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(body)
	seal := sha256.Sum256(append([]byte("rag-push-manifest-v1\x00"), digest[:]...))
	return target, body, protocol.Seal{Parts: 1, ManifestHash: hex.EncodeToString(seal[:])}
}

// Opt in because this deliberately fills all 16 session slots and writes
// several hundred MiB of disposable metadata. Each request must eventually
// complete, not merely be rejected to meet a memory target.
func TestDaemonManifestMemory(t *testing.T) {
	if os.Getenv("RAG_MEMORY_LOAD") != "1" {
		t.Skip("set RAG_MEMORY_LOAD=1 for the local daemon memory regression")
	}
	f := newCLI(t, true)
	repo := f.createRepo(t, "wide")["id"].(string)
	server := config.Remote{URL: "https://" + f.addr, TokenFile: f.dir + "/token", CAFile: f.dir + "/cert.pem"}
	token, roots, err := server.Credentials()
	if err != nil {
		t.Fatal(err)
	}
	client, err := remote.New(server.URL, token, "en", roots)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	target, raw, seal := wideManifest(t)
	const parallel = 16
	var ids [parallel]string
	for i := range ids {
		s, err := client.CreatePush(ctx, repo, protocol.CreatePush{Target: target, IdempotencyKey: fmt.Sprintf("wide-%d", i)})
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = s.ID
	}
	idle := peakKiB(t, f.pid)
	type result struct {
		busy int
		err  error
	}
	start := make(chan struct{})
	results := make(chan result, parallel)
	for _, id := range ids {
		go func() {
			<-start
			for n := 0; ; n++ {
				err := client.StagePart(ctx, id, 0, raw)
				var api *protocol.APIError
				// Match the normal client budget: at most three retries.
				if n == 3 || !errors.As(err, &api) || api.Status != 503 || api.Code != "busy" || !api.Retryable || api.RetryAfter != "1" {
					results <- result{n, err}
					return
				}
				select {
				case <-time.After(time.Second):
				case <-ctx.Done():
					results <- result{n, ctx.Err()}
					return
				}
			}
		}()
	}
	begin := time.Now()
	close(start)
	busy := 0
	for range ids {
		r := <-results
		busy += r.busy
		if r.err != nil {
			t.Error(r.err)
		}
	}
	after := peakKiB(t, f.pid)
	t.Logf("ragd: idle %.1f MiB, %d concurrent parts of %d bytes: peak %.1f MiB, %d busy responses, elapsed %s", float64(idle)/1024, parallel, len(raw), float64(after)/1024, busy, time.Since(begin).Round(time.Millisecond))
	if t.Failed() {
		return
	}
	for _, id := range ids[1:] {
		if _, err := client.AbortPush(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := client.Reserve(ctx, ids[0], seal); err != nil {
		t.Fatal(err)
	}
	s, err := client.Finalize(ctx, ids[0])
	if err != nil || s.Result == nil || *s.Result != target {
		t.Fatalf("finalize: %s %v", s.State, err)
	}
	f.checkRemote(t, repo, target.String(), 0)
	peak := peakKiB(t, f.pid)
	t.Logf("ragd peak including reserve and finalize: %.1f MiB", float64(peak)/1024)
	if peak > 256*1024 {
		t.Fatalf("daemon peak %d KiB exceeds 256 MiB workload budget", peak)
	}
}
