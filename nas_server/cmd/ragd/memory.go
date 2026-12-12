package main

import (
	"os"
	"runtime/debug"
)

// This is a GC target for Go-managed memory, not a limit on process RSS.
// Leave room for SQLite, TLS, native allocations and file cache on the
// shared 4 GB host. Keep a tighter runtime setting supplied by the operator.
const goMemoryBudget = 160 << 20

func configureGoMemory() {
	if debug.SetMemoryLimit(-1) > goMemoryBudget {
		debug.SetMemoryLimit(goMemoryBudget)
	}
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(70)
	}
}
