package main

import (
	"runtime/debug"
	"testing"
)

func TestGoMemoryBudget(t *testing.T) {
	oldLimit := debug.SetMemoryLimit(-1)
	oldGC := debug.SetGCPercent(100)
	defer debug.SetMemoryLimit(oldLimit)
	defer debug.SetGCPercent(oldGC)
	t.Setenv("GOGC", "")
	debug.SetMemoryLimit(640 << 20)
	configureGoMemory()
	if got := debug.SetMemoryLimit(-1); got != 160<<20 {
		t.Fatalf("Go target = %d", got)
	}
	if got := debug.SetGCPercent(40); got != 70 {
		t.Fatalf("default GC percent = %d", got)
	}
	t.Setenv("GOGC", "40")
	debug.SetMemoryLimit(96 << 20)
	configureGoMemory()
	if debug.SetMemoryLimit(-1) != 96<<20 || debug.SetGCPercent(40) != 40 {
		t.Fatal("overrode lower operator budgets")
	}
}
