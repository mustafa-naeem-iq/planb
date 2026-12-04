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

	// Pre-create ancestor cgroup.subtree_control files to simulate real cgroup2fs delegation.
	for _, rel := range []string{"", "root", "root/rails"} {
		dir := filepath.Join(tmp, filepath.FromSlash(rel))
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cgroup.subtree_control"), nil, 0644); err != nil {
			t.Fatalf("write subtree_control in %s: %v", dir, err)
		}
	}

	r := alloc.Resources{
		MemoryBytes: 256 * alloc.MiB,
		CPUMilli:    200,
	}
	if err := runtime.ApplyCgroupLimits(tmp, "root/rails/python", r, 4242); err != nil {
		t.Fatalf("ApplyCgroupLimits failed: %v", err)
	}

	cgDir := filepath.Join(tmp, "root", "rails", "python")
	checkFile := func(dir, name, want string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read %s/%s: %v", dir, name, err)
		}
		if string(raw) != want {
			t.Fatalf("%s/%s = %q, want %q", dir, name, string(raw), want)
		}
	}

	checkFile(cgDir, "memory.max", "268435456\n")
	checkFile(cgDir, "cpu.max", "20000 100000\n")

	// Leaf process must live in <cgDir>/self/cgroup.procs (No Internal Process Constraint).
	if _, err := os.Stat(filepath.Join(cgDir, "cgroup.procs")); err == nil {
		t.Fatalf("expected no direct cgroup.procs in non-leaf %s", cgDir)
	}
	checkFile(filepath.Join(cgDir, "self"), "cgroup.procs", "4242\n")

	// Ancestor cgroup.subtree_control files must enable cpu and memory delegation.
	for _, rel := range []string{"", "root", "root/rails"} {
		checkFile(filepath.Join(tmp, filepath.FromSlash(rel)), "cgroup.subtree_control", "+cpu +memory\n")
	}

	// CleanupCgroup removes empty leaf/self and target directory (matches cgroup2fs rmdir semantics).
	emptyDir := filepath.Join(tmp, "empty", "self")
	if err := os.MkdirAll(emptyDir, 0755); err != nil {
		t.Fatalf("mkdir %s: %v", emptyDir, err)
	}
	runtime.CleanupCgroup(tmp, "empty")
	if _, err := os.Stat(filepath.Join(tmp, "empty")); !os.IsNotExist(err) {
		t.Fatalf("expected empty cgroup dir removed after CleanupCgroup, stat err=%v", err)
	}
}
