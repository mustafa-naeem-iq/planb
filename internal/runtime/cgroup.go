package runtime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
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

// ApplyCgroupLimits writes memory.max, cpu.max, and attaches pid under baseDir/relPath.
func ApplyCgroupLimits(baseDir, relPath string, r alloc.Resources, pid int) error {
	dir := filepath.Join(baseDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("cgroup mkdir %s: %w", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.max"), []byte(MemoryMaxString(r.MemoryBytes)+"\n"), 0644); err != nil {
		return fmt.Errorf("cgroup memory.max: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cpu.max"), []byte(CPUMaxString(r.CPUMilli)+"\n"), 0644); err != nil {
		return fmt.Errorf("cgroup cpu.max: %w", err)
	}
	if pid > 0 {
		if err := os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte(strconv.Itoa(pid)+"\n"), 0644); err != nil {
			return fmt.Errorf("cgroup cgroup.procs: %w", err)
		}
	}
	return nil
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
