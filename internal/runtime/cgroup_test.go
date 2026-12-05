package runtime_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mustafa-naeem-iq/planb/internal/runtime"
)

func TestAttachCgroupAndReadUsage(t *testing.T) {
	tmp := t.TempDir()

	// Pre-create ancestor cgroup.subtree_control files to simulate real cgroup2fs delegation.
	for _, rel := range []string{"", "root", "root/outer"} {
		dir := filepath.Join(tmp, filepath.FromSlash(rel))
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cgroup.subtree_control"), nil, 0644); err != nil {
			t.Fatalf("write subtree_control in %s: %v", dir, err)
		}
	}

	if err := runtime.AttachCgroup(tmp, "root/outer/inner", 4242); err != nil {
		t.Fatalf("AttachCgroup failed: %v", err)
	}

	cgDir := filepath.Join(tmp, "root", "outer", "inner")

	// Dynamic model must NOT write static memory.max or cpu.max caps.
	if _, err := os.Stat(filepath.Join(cgDir, "memory.max")); err == nil {
		t.Fatalf("unexpected memory.max written in dynamic mode")
	}
	if _, err := os.Stat(filepath.Join(cgDir, "cpu.max")); err == nil {
		t.Fatalf("unexpected cpu.max written in dynamic mode")
	}

	// Leaf process must live in <cgDir>/self/cgroup.procs.
	gotProcs, err := os.ReadFile(filepath.Join(cgDir, "self", "cgroup.procs"))
	if err != nil || string(gotProcs) != "4242\n" {
		t.Fatalf("self/cgroup.procs = %q (%v), want 4242\\n", string(gotProcs), err)
	}

	// Ancestor cgroup.subtree_control files must enable cpu and memory accounting/delegation.
	for _, rel := range []string{"", "root", "root/outer"} {
		got, err := os.ReadFile(filepath.Join(tmp, filepath.FromSlash(rel), "cgroup.subtree_control"))
		if err != nil || string(got) != "+cpu +memory\n" {
			t.Fatalf("%s/cgroup.subtree_control = %q (%v)", rel, string(got), err)
		}
	}

	// Simulate kernel cgroup2fs memory.current and cpu.stat rollups under root/outer.
	outerDir := filepath.Join(tmp, "root", "outer")
	if err := os.WriteFile(filepath.Join(outerDir, "memory.current"), []byte("31457280\n"), 0644); err != nil {
		t.Fatalf("write memory.current: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outerDir, "cpu.stat"), []byte("usage_usec 12500\nuser_usec 10000\nsystem_usec 2500\n"), 0644); err != nil {
		t.Fatalf("write cpu.stat: %v", err)
	}

	memBytes, cpuUsec, err := runtime.ReadCgroupUsage(tmp, "root/outer")
	if err != nil {
		t.Fatalf("ReadCgroupUsage failed: %v", err)
	}
	if memBytes != 31457280 || cpuUsec != 12500 {
		t.Fatalf("ReadCgroupUsage = (%d, %d), want (31457280, 12500)", memBytes, cpuUsec)
	}

	// CleanupCgroup removes empty leaf/self and target directory.
	emptyDir := filepath.Join(tmp, "empty", "self")
	if err := os.MkdirAll(emptyDir, 0755); err != nil {
		t.Fatalf("mkdir %s: %v", emptyDir, err)
	}
	runtime.CleanupCgroup(tmp, "empty")
	if _, err := os.Stat(filepath.Join(tmp, "empty")); !os.IsNotExist(err) {
		t.Fatalf("expected empty cgroup dir removed after CleanupCgroup, stat err=%v", err)
	}
}

func TestIsSysFsCgroupPath(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"/sys/fs/cgroup", true},
		{"/sys/fs/cgroup/", true},
		{"/sys/fs/cgroup/planb", true},
		{"/sys/fs/cgroup2", false},
		{"/tmp/cg", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := runtime.IsSysFsCgroupPath(tc.path); got != tc.want {
			t.Errorf("IsSysFsCgroupPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}
