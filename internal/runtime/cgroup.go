package runtime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"

	"planb/internal/alloc"
	"planb/internal/universe"
)

const defaultCgroupPeriodUS = 100000

var ErrLinuxRequired = errors.New("runtime: real namespace/cgroup isolation requires Linux (use --dry-run on macOS to explore the 9P universe tree)")

// CPUMaxString formats a CPUMilli value (1000 = 100% of one core) into cgroups v2 cpu.max format.
func CPUMaxString(cpuMilli uint64) string {
	quota := cpuMilli * 100 // 1000m -> 100000us per 100000us period
	if quota == 0 {
		quota = 1000
	}
	return fmt.Sprintf("%d %d", quota, defaultCgroupPeriodUS)
}

// MemoryMaxString formats bytes into cgroups v2 memory.max format.
func MemoryMaxString(memBytes uint64) string {
	return strconv.FormatUint(memBytes, 10)
}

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

// ApplyCgroupLimits writes memory.max, cpu.max, delegates controllers down the tree,
// and attaches pid to a leaf "self" sub-cgroup to satisfy the cgroups v2 no-internal-process constraint.
func ApplyCgroupLimits(baseDir, relPath string, r alloc.Resources, pid int) error {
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

	if err := os.WriteFile(filepath.Join(cur, "memory.max"), []byte(MemoryMaxString(r.MemoryBytes)+"\n"), 0644); err != nil {
		return fmt.Errorf("cgroup memory.max: %w", err)
	}
	if err := os.WriteFile(filepath.Join(cur, "cpu.max"), []byte(CPUMaxString(r.CPUMilli)+"\n"), 0644); err != nil {
		return fmt.Errorf("cgroup cpu.max: %w", err)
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
