package runtime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/mustafa-naeem-iq/planb/internal/universe"
)

var ErrLinuxRequired = errors.New("runtime: real namespace/cgroup isolation requires Linux (use --dry-run on macOS to explore the 9P universe tree)")

func enableSubtreeControl(dir string) error {
	p := filepath.Join(dir, "cgroup.subtree_control")
	if _, err := os.Stat(p); err != nil {
		return nil
	}
	if err := os.WriteFile(p, []byte("+cpu +memory\n"), 0644); err != nil {
		return fmt.Errorf("cgroup subtree_control %s: %w", p, err)
	}
	return nil
}

// AttachCgroup ensures the hierarchical cgroups v2 tree exists with cpu+memory accounting
// enabled down all ancestors and attaches pid to <baseDir>/<relPath>/self/cgroup.procs
// without imposing static memory.max or cpu.max caps.
func AttachCgroup(baseDir, relPath string, pid int) error {
	if err := os.MkdirAll(baseDir, 0755); err != nil {
		return fmt.Errorf("cgroup mkdir %s: %w", baseDir, err)
	}

	cur := baseDir
	parts := strings.Split(filepath.ToSlash(relPath), "/")
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if err := enableSubtreeControl(cur); err != nil {
			return err
		}
		cur = filepath.Join(cur, part)
		if err := os.MkdirAll(cur, 0755); err != nil {
			return fmt.Errorf("cgroup mkdir %s: %w", cur, err)
		}
	}

	if pid > 0 {
		_ = enableSubtreeControl(cur)
		leafDir := filepath.Join(cur, "self")
		if err := os.MkdirAll(leafDir, 0755); err != nil {
			return fmt.Errorf("cgroup mkdir %s: %w", leafDir, err)
		}
		if err := os.WriteFile(filepath.Join(leafDir, "cgroup.procs"), []byte(strconv.Itoa(pid)+"\n"), 0644); err != nil {
			return fmt.Errorf("cgroup cgroup.procs: %w", err)
		}
	}
	return nil
}

// ReadCgroupUsage reads bottom-up cgroups v2 memory.current and cpu.stat usage_usec
// (which automatically include self + all descendant Universes).
func ReadCgroupUsage(baseDir, relPath string) (memBytes uint64, cpuUsec uint64, err error) {
	dir := filepath.Join(baseDir, filepath.FromSlash(relPath))

	memRaw, err := os.ReadFile(filepath.Join(dir, "memory.current"))
	if err != nil {
		return 0, 0, err
	}
	memBytes, err = strconv.ParseUint(strings.TrimSpace(string(memRaw)), 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("cgroup parse memory.current: %w", err)
	}

	cpuRaw, err := os.ReadFile(filepath.Join(dir, "cpu.stat"))
	if err == nil {
		for _, line := range strings.Split(string(cpuRaw), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 && fields[0] == "usage_usec" {
				if v, perr := strconv.ParseUint(fields[1], 10, 64); perr == nil {
					cpuUsec = v
				}
				break
			}
		}
	}
	return memBytes, cpuUsec, nil
}

// IsSysFsCgroupPath reports whether path lives under Linux's default /sys/fs/cgroup hierarchy.
func IsSysFsCgroupPath(path string) bool {
	if path == "" {
		return false
	}
	clean := filepath.Clean(path)
	return clean == "/sys/fs/cgroup" || strings.HasPrefix(clean, "/sys/fs/cgroup/")
}

// CleanupCgroup removes the leaf "self" sub-cgroup and target cgroup directory (best-effort).
func CleanupCgroup(baseDir, relPath string) {
	if baseDir == "" || relPath == "" {
		return
	}
	dir := filepath.Join(baseDir, filepath.FromSlash(relPath))
	_ = os.Remove(filepath.Join(dir, "self"))
	_ = os.Remove(dir)
}

// DryRunSpawner simulates process handles in memory so the 9P recursive tree can be exercised on macOS.
type DryRunSpawner struct {
	seq atomic.Int64
}

func NewDryRunSpawner() *DryRunSpawner {
	d := &DryRunSpawner{}
	d.seq.Store(1000)
	return d
}

type dryRunProc struct {
	pid int
}

func (p *dryRunProc) PID() int    { return p.pid }
func (p *dryRunProc) Kill() error { return nil }

func (d *DryRunSpawner) Spawn(_ universe.Spec) (universe.Process, error) {
	return &dryRunProc{pid: int(d.seq.Add(1))}, nil
}
