package alloc

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
)

var (
	ErrInvalidResources   = errors.New("alloc: invalid resource specification")
	ErrInsufficientMemory = errors.New("alloc: insufficient memory available in parent universe")
	ErrInsufficientCPU    = errors.New("alloc: insufficient CPU available in parent universe")
	ErrBelowAllocated     = errors.New("alloc: new limit is below currently allocated child universes")
)

const (
	KiB uint64 = 1024
	MiB uint64 = 1024 * KiB
	GiB uint64 = 1024 * MiB
	TiB uint64 = 1024 * GiB
)

// Resources represents a concrete slice of physical resources owned by a Universe.
// CPUMilli uses 1000 = 100% of one CPU core (e.g., 30% = 300).
type Resources struct {
	MemoryBytes uint64
	CPUMilli    uint64
}

// Validate checks that Resources specify positive bounds.
func (r Resources) Validate() error {
	if r.MemoryBytes == 0 || r.CPUMilli == 0 {
		return ErrInvalidResources
	}
	return nil
}

// ParseMemory parses strings like "512B", "64K", "256M", "2G", "1T", or raw bytes.
func ParseMemory(s string) (uint64, error) {
	raw := strings.TrimSpace(strings.ToUpper(s))
	if raw == "" {
		return 0, fmt.Errorf("%w: empty memory value", ErrInvalidResources)
	}

	var mult uint64 = 1
	numStr := raw
	switch {
	case strings.HasSuffix(raw, "TIB"):
		mult, numStr = TiB, strings.TrimSuffix(raw, "TIB")
	case strings.HasSuffix(raw, "GIB"):
		mult, numStr = GiB, strings.TrimSuffix(raw, "GIB")
	case strings.HasSuffix(raw, "MIB"):
		mult, numStr = MiB, strings.TrimSuffix(raw, "MIB")
	case strings.HasSuffix(raw, "KIB"):
		mult, numStr = KiB, strings.TrimSuffix(raw, "KIB")
	case strings.HasSuffix(raw, "T"):
		mult, numStr = TiB, strings.TrimSuffix(raw, "T")
	case strings.HasSuffix(raw, "G"):
		mult, numStr = GiB, strings.TrimSuffix(raw, "G")
	case strings.HasSuffix(raw, "M"):
		mult, numStr = MiB, strings.TrimSuffix(raw, "M")
	case strings.HasSuffix(raw, "K"):
		mult, numStr = KiB, strings.TrimSuffix(raw, "K")
	case strings.HasSuffix(raw, "B"):
		mult, numStr = 1, strings.TrimSuffix(raw, "B")
	}

	val, err := strconv.ParseUint(numStr, 10, 64)
	if err != nil || val == 0 {
		return 0, fmt.Errorf("%w: memory %q", ErrInvalidResources, s)
	}
	if val > math.MaxUint64/mult {
		return 0, fmt.Errorf("%w: memory overflow %q", ErrInvalidResources, s)
	}
	return val * mult, nil
}

// FormatMemory renders bytes in concise human-readable units.
func FormatMemory(b uint64) string {
	if b == 0 {
		return "0B"
	}
	switch {
	case b%TiB == 0:
		return fmt.Sprintf("%dT", b/TiB)
	case b%GiB == 0:
		return fmt.Sprintf("%dG", b/GiB)
	case b%MiB == 0:
		return fmt.Sprintf("%dM", b/MiB)
	case b%KiB == 0:
		return fmt.Sprintf("%dK", b/KiB)
	default:
		return fmt.Sprintf("%dB", b)
	}
}

// ParseCPU parses percentages ("30%", "100%") or millicores ("500m").
func ParseCPU(s string) (uint64, error) {
	raw := strings.TrimSpace(s)
	if raw == "" {
		return 0, fmt.Errorf("%w: empty cpu value", ErrInvalidResources)
	}

	switch {
	case strings.HasSuffix(raw, "%"):
		numStr := strings.TrimSuffix(raw, "%")
		val, err := strconv.ParseUint(numStr, 10, 64)
		if err != nil || val == 0 {
			return 0, fmt.Errorf("%w: cpu %q", ErrInvalidResources, s)
		}
		if val > math.MaxUint64/10 {
			return 0, fmt.Errorf("%w: cpu overflow %q", ErrInvalidResources, s)
		}
		return val * 10, nil
	case strings.HasSuffix(raw, "m") || strings.HasSuffix(raw, "M"):
		numStr := raw[:len(raw)-1]
		val, err := strconv.ParseUint(numStr, 10, 64)
		if err != nil || val == 0 {
			return 0, fmt.Errorf("%w: cpu %q", ErrInvalidResources, s)
		}
		return val, nil
	default:
		return 0, fmt.Errorf("%w: cpu %q (use %% or m)", ErrInvalidResources, s)
	}
}

// FormatCPU renders CPU millicores concisely ("30%" when divisible by 10, else "125m").
func FormatCPU(milli uint64) string {
	if milli%10 == 0 {
		return fmt.Sprintf("%d%%", milli/10)
	}
	return fmt.Sprintf("%dm", milli)
}

// Allocator enforces strict hierarchical resource conservation for a Universe:
// sum(children) <= total at all times.
type Allocator struct {
	mu        sync.RWMutex
	total     Resources
	allocated Resources
}

func New(total Resources) (*Allocator, error) {
	if err := total.Validate(); err != nil {
		return nil, err
	}
	return &Allocator{total: total}, nil
}

func (a *Allocator) Total() Resources {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.total
}

func (a *Allocator) Allocated() Resources {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.allocated
}

func (a *Allocator) Available() Resources {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return Resources{
		MemoryBytes: a.total.MemoryBytes - a.allocated.MemoryBytes,
		CPUMilli:    a.total.CPUMilli - a.allocated.CPUMilli,
	}
}

func (a *Allocator) Allocate(req Resources) error {
	if err := req.Validate(); err != nil {
		return err
	}
	return a.AllocateDelta(req.MemoryBytes, req.CPUMilli)
}

// AllocateDelta reserves non-negative incremental memory and/or CPU atomically.
func (a *Allocator) AllocateDelta(memBytes, cpuMilli uint64) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	availMem := a.total.MemoryBytes - a.allocated.MemoryBytes
	if memBytes > availMem {
		return fmt.Errorf("%w: requested %s, available %s",
			ErrInsufficientMemory, FormatMemory(memBytes), FormatMemory(availMem))
	}

	availCPU := a.total.CPUMilli - a.allocated.CPUMilli
	if cpuMilli > availCPU {
		return fmt.Errorf("%w: requested %s, available %s",
			ErrInsufficientCPU, FormatCPU(cpuMilli), FormatCPU(availCPU))
	}

	a.allocated.MemoryBytes += memBytes
	a.allocated.CPUMilli += cpuMilli
	return nil
}

func (a *Allocator) Release(r Resources) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if r.MemoryBytes >= a.allocated.MemoryBytes {
		a.allocated.MemoryBytes = 0
	} else {
		a.allocated.MemoryBytes -= r.MemoryBytes
	}

	if r.CPUMilli >= a.allocated.CPUMilli {
		a.allocated.CPUMilli = 0
	} else {
		a.allocated.CPUMilli -= r.CPUMilli
	}
}

func (a *Allocator) Resize(newTotal Resources) error {
	if err := newTotal.Validate(); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	if newTotal.MemoryBytes < a.allocated.MemoryBytes || newTotal.CPUMilli < a.allocated.CPUMilli {
		return fmt.Errorf("%w: requested (%s, %s), allocated (%s, %s)",
			ErrBelowAllocated,
			FormatMemory(newTotal.MemoryBytes), FormatCPU(newTotal.CPUMilli),
			FormatMemory(a.allocated.MemoryBytes), FormatCPU(a.allocated.CPUMilli))
	}
	a.total = newTotal
	return nil
}
