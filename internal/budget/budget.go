package budget

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
)

var (
	ErrInvalidBudget      = errors.New("budget: invalid resource specification")
	ErrInsufficientMemory = errors.New("budget: insufficient memory available in parent universe")
	ErrInsufficientCPU    = errors.New("budget: insufficient CPU available in parent universe")
	ErrBelowAllocated     = errors.New("budget: new limit is below currently allocated child universes")
)

const (
	KiB uint64 = 1024
	MiB uint64 = 1024 * KiB
	GiB uint64 = 1024 * MiB
	TiB uint64 = 1024 * GiB
)

// Budget represents a concrete slice of physical resources owned by a Universe.
// CPUMilli uses 1000 = 100% of one CPU core (e.g., 30% = 300).
type Budget struct {
	MemoryBytes uint64
	CPUMilli    uint64
}

// Validate checks that a Budget specifies positive resource bounds.
func (b Budget) Validate() error {
	if b.MemoryBytes == 0 || b.CPUMilli == 0 {
		return ErrInvalidBudget
	}
	return nil
}

// ParseMemory parses strings like "512B", "64K", "256M", "2G", "1T", or raw bytes.
func ParseMemory(s string) (uint64, error) {
	raw := strings.TrimSpace(strings.ToUpper(s))
	if raw == "" {
		return 0, fmt.Errorf("%w: empty memory value", ErrInvalidBudget)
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
		return 0, fmt.Errorf("%w: memory %q", ErrInvalidBudget, s)
	}
	if val > math.MaxUint64/mult {
		return 0, fmt.Errorf("%w: memory overflow %q", ErrInvalidBudget, s)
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
		return 0, fmt.Errorf("%w: empty cpu value", ErrInvalidBudget)
	}

	switch {
	case strings.HasSuffix(raw, "%"):
		numStr := strings.TrimSuffix(raw, "%")
		val, err := strconv.ParseUint(numStr, 10, 64)
		if err != nil || val == 0 {
			return 0, fmt.Errorf("%w: cpu %q", ErrInvalidBudget, s)
		}
		if val > math.MaxUint64/10 {
			return 0, fmt.Errorf("%w: cpu overflow %q", ErrInvalidBudget, s)
		}
		return val * 10, nil
	case strings.HasSuffix(raw, "m") || strings.HasSuffix(raw, "M"):
		numStr := raw[:len(raw)-1]
		val, err := strconv.ParseUint(numStr, 10, 64)
		if err != nil || val == 0 {
			return 0, fmt.Errorf("%w: cpu %q", ErrInvalidBudget, s)
		}
		return val, nil
	default:
		return 0, fmt.Errorf("%w: cpu %q (use %% or m)", ErrInvalidBudget, s)
	}
}

// FormatCPU renders CPU millicores concisely ("30%" when divisible by 10, else "125m").
func FormatCPU(milli uint64) string {
	if milli%10 == 0 {
		return fmt.Sprintf("%d%%", milli/10)
	}
	return fmt.Sprintf("%dm", milli)
}

// Pool enforces strict hierarchical resource conservation for a Universe:
// sum(children) <= total at all times.
type Pool struct {
	mu        sync.RWMutex
	total     Budget
	allocated Budget
}

func NewPool(total Budget) (*Pool, error) {
	if err := total.Validate(); err != nil {
		return nil, err
	}
	return &Pool{total: total}, nil
}

func (p *Pool) Total() Budget {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.total
}

func (p *Pool) Allocated() Budget {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.allocated
}

func (p *Pool) Available() Budget {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return Budget{
		MemoryBytes: p.total.MemoryBytes - p.allocated.MemoryBytes,
		CPUMilli:    p.total.CPUMilli - p.allocated.CPUMilli,
	}
}

func (p *Pool) Allocate(req Budget) error {
	if err := req.Validate(); err != nil {
		return err
	}
	return p.AllocateDelta(req.MemoryBytes, req.CPUMilli)
}

// AllocateDelta reserves non-negative incremental memory and/or CPU from the pool atomically.
func (p *Pool) AllocateDelta(memBytes, cpuMilli uint64) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	availMem := p.total.MemoryBytes - p.allocated.MemoryBytes
	if memBytes > availMem {
		return fmt.Errorf("%w: requested %s, available %s",
			ErrInsufficientMemory, FormatMemory(memBytes), FormatMemory(availMem))
	}

	availCPU := p.total.CPUMilli - p.allocated.CPUMilli
	if cpuMilli > availCPU {
		return fmt.Errorf("%w: requested %s, available %s",
			ErrInsufficientCPU, FormatCPU(cpuMilli), FormatCPU(availCPU))
	}

	p.allocated.MemoryBytes += memBytes
	p.allocated.CPUMilli += cpuMilli
	return nil
}

func (p *Pool) Release(b Budget) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if b.MemoryBytes >= p.allocated.MemoryBytes {
		p.allocated.MemoryBytes = 0
	} else {
		p.allocated.MemoryBytes -= b.MemoryBytes
	}

	if b.CPUMilli >= p.allocated.CPUMilli {
		p.allocated.CPUMilli = 0
	} else {
		p.allocated.CPUMilli -= b.CPUMilli
	}
}

func (p *Pool) Resize(newTotal Budget) error {
	if err := newTotal.Validate(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	if newTotal.MemoryBytes < p.allocated.MemoryBytes || newTotal.CPUMilli < p.allocated.CPUMilli {
		return fmt.Errorf("%w: requested (%s, %s), allocated (%s, %s)",
			ErrBelowAllocated,
			FormatMemory(newTotal.MemoryBytes), FormatCPU(newTotal.CPUMilli),
			FormatMemory(p.allocated.MemoryBytes), FormatCPU(p.allocated.CPUMilli))
	}
	p.total = newTotal
	return nil
}
