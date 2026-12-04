package runtime_test

import (
	"os"
	"path/filepath"
	"testing"

	"planb/internal/alloc"
	"planb/internal/runtime"
)

func TestCgroupV2FormattingAndApply(t *testing.T) {
	if got := runtime.CPUMaxString(300); got != "30000 100000" {
		t.Fatalf("CPUMaxString(300) = %q, want %q", got, "30000 100000")
	}
	if got := runtime.CPUMaxString(1500); got != "150000 100000" {
		t.Fatalf("CPUMaxString(1500) = %q, want %q", got, "150000 100000")
	}

	tmp := t.TempDir()
	r := alloc.Resources{
		MemoryBytes: 256 * alloc.MiB,
		CPUMilli:    200,
	}
	if err := runtime.ApplyCgroupLimits(tmp, "root/rails/python", r, 4242); err != nil {
		t.Fatalf("ApplyCgroupLimits failed: %v", err)
	}

	cgDir := filepath.Join(tmp, "root", "rails", "python")
	checkFile := func(name, want string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(cgDir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if string(raw) != want {
			t.Fatalf("%s = %q, want %q", name, string(raw), want)
		}
	}

	checkFile("memory.max", "268435456\n")
	checkFile("cpu.max", "20000 100000\n")
	checkFile("cgroup.procs", "4242\n")
}
