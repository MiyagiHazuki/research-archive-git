//go:build linux && cgo

package acceptance_test

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"
)

// This opt-in workload exercises the actual CLI and HTTPS daemon, including
// physical allocation and durable writes. Report timings, not a machine-specific
// pass threshold. The source and destination together need about 2.5 GB.
func TestLargeProjectPush(t *testing.T) {
	if os.Getenv("RAG_UPLOAD_BENCH") != "1" {
		t.Skip("use make upload-bench to exercise a 3,770-file push")
	}
	f := newCLIWithTimeout(t, true, 6*time.Minute)
	f.run(t, "ragctl", 0, "quota", "set", "alice", "--limit", "4GiB")
	repo := f.createRepo(t, "large")["id"].(string)
	dir := t.TempDir()
	const files, size = 3770, 330462
	rng := rand.New(rand.NewSource(89)) // Reproducible, distinct synthetic file contents.
	data := make([]byte, size)
	for i := range files {
		group := filepath.Join(dir, fmt.Sprintf("batch%03d", i/80))
		if i%80 == 0 {
			if err := os.Mkdir(group, 0700); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := rng.Read(data); err != nil {
			t.Fatal(err)
		}
		writePrivate(t, filepath.Join(group, fmt.Sprintf("sample%05d.bin", i)), data)
	}
	f.rag(t, 0, "init", repo, dir)
	start := time.Now()
	head := f.commit(t, dir, repo, "large project")
	elapsed := time.Since(start)
	f.checkRemote(t, repo, head, files*size)
	t.Logf("%d files, %d bytes: %s end to end, %.2f MB/s, ragd peak %.1f MiB", files, files*size,
		elapsed.Round(time.Millisecond), files*size/1e6/elapsed.Seconds(), float64(peakKiB(t, f.pid))/1024)

	// Block requests overlap, so their individual durations must not be
	// summed to estimate throughput. Report control phases separately.
	log, err := os.ReadFile(filepath.Join(f.dir, "ragd.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"manifest", "reserve", "objects", "finalize"} {
		pattern := regexp.MustCompile(`route=pushes\.` + phase + ` status=2\d\d duration_ms=(\d+)`)
		matches := pattern.FindAllSubmatch(log, -1)
		if len(matches) == 0 {
			t.Fatalf("no successful %s timing", phase)
		}
		var total, longest int
		for _, entry := range matches {
			ms, err := strconv.Atoi(string(entry[1]))
			if err != nil {
				t.Fatal(err)
			}
			total += ms
			longest = max(longest, ms)
		}
		t.Logf("%s: %d requests, mean %.1f ms, max %d ms", phase, len(matches), float64(total)/float64(len(matches)), longest)
	}
}
