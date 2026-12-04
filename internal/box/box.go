package box

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"planb/internal/budget"
)

var (
	ErrInvalidName    = errors.New("box: invalid box name")
	ErrAlreadyExists  = errors.New("box: child box already exists")
	ErrNotRunning     = errors.New("box: box is not running")
	ErrInvalidCommand = errors.New("box: invalid ctl command")
)

type State string

const (
	StateRunning State = "running"
	StateStopped State = "stopped"
)

// Spec defines the parameters for spawning a child Box.
type Spec struct {
	Name       string
	Command    []string
	RootFS     string
	Budget     budget.Budget
	CgroupPath string
}

// Process represents an OS-level process owned by a Box.
type Process interface {
	PID() int
	Kill() error
}

// Spawner isolates platform-specific process/namespace creation (Linux vs mock/stub).
type Spawner interface {
	Spawn(spec Spec) (Process, error)
}

// Box is a recursive, resource-budgeted node in the PlanB universe tree.
type Box struct {
	mu       sync.RWMutex
	name     string
	state    State
	command  []string
	rootFS   string
	parent   *Box
	pool     *budget.Pool
	children map[string]*Box
	services map[string]string
	proc     Process
	spawner  Spawner
}

func validateName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00 \t\n\r") {
		return fmt.Errorf("%w: %q", ErrInvalidName, name)
	}
	return nil
}

// NewRoot creates the top-level Box owning the entire resource budget.
func NewRoot(name string, total budget.Budget, spawner Spawner) (*Box, error) {
	if err := validateName(name); err != nil {
		return nil, err
	}
	pool, err := budget.NewPool(total)
	if err != nil {
		return nil, err
	}
	return &Box{
		name:     name,
		state:    StateRunning,
		pool:     pool,
		children: make(map[string]*Box),
		services: make(map[string]string),
		spawner:  spawner,
	}, nil
}

// Name returns the immutable name of this Box.
func (b *Box) Name() string {
	return b.name
}

func (b *Box) State() State {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.state
}

func (b *Box) PID() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.proc == nil {
		return 0
	}
	return b.proc.PID()
}

func (b *Box) Path() string {
	var parts []string
	for cur := b; cur != nil; cur = cur.parent {
		parts = append(parts, cur.Name())
	}
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return strings.Join(parts, "/")
}

func (b *Box) Budget() budget.Budget    { return b.pool.Total() }
func (b *Box) Allocated() budget.Budget { return b.pool.Allocated() }
func (b *Box) Available() budget.Budget { return b.pool.Available() }

func (b *Box) Child(name string) (*Box, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	c, ok := b.children[name]
	return c, ok
}

func (b *Box) Children() []*Box {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]*Box, 0, len(b.children))
	for _, c := range b.children {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out
}

func (b *Box) RegisterService(name, endpoint string) error {
	if err := validateName(name); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state != StateRunning {
		return ErrNotRunning
	}
	b.services[name] = endpoint
	return nil
}

func (b *Box) Services() map[string]string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	cp := make(map[string]string, len(b.services))
	for k, v := range b.services {
		cp[k] = v
	}
	return cp
}

// SpawnChild carves spec.Budget from this Box's remaining budget and creates a nested child Box.
func (b *Box) SpawnChild(spec Spec) (*Box, error) {
	if err := validateName(spec.Name); err != nil {
		return nil, err
	}
	if err := spec.Budget.Validate(); err != nil {
		return nil, err
	}

	b.mu.Lock()
	if b.state != StateRunning {
		b.mu.Unlock()
		return nil, ErrNotRunning
	}
	if _, exists := b.children[spec.Name]; exists {
		b.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrAlreadyExists, spec.Name)
	}
	if err := b.pool.Allocate(spec.Budget); err != nil {
		b.mu.Unlock()
		return nil, err
	}

	childPool, err := budget.NewPool(spec.Budget)
	if err != nil {
		b.pool.Release(spec.Budget)
		b.mu.Unlock()
		return nil, err
	}

	spawner := b.spawner
	b.mu.Unlock()

	spec.CgroupPath = b.Path() + "/" + spec.Name

	var proc Process
	if spawner != nil && len(spec.Command) > 0 {
		proc, err = spawner.Spawn(spec)
		if err != nil {
			b.pool.Release(spec.Budget)
			return nil, err
		}
	}

	cmdCopy := append([]string(nil), spec.Command...)
	child := &Box{
		name:     spec.Name,
		state:    StateRunning,
		command:  cmdCopy,
		rootFS:   spec.RootFS,
		parent:   b,
		pool:     childPool,
		children: make(map[string]*Box),
		services: make(map[string]string),
		proc:     proc,
		spawner:  spawner,
	}

	b.mu.Lock()
	if b.state != StateRunning {
		b.mu.Unlock()
		if proc != nil {
			_ = proc.Kill()
		}
		b.pool.Release(spec.Budget)
		return nil, ErrNotRunning
	}
	if _, exists := b.children[spec.Name]; exists {
		b.mu.Unlock()
		if proc != nil {
			_ = proc.Kill()
		}
		b.pool.Release(spec.Budget)
		return nil, fmt.Errorf("%w: %s", ErrAlreadyExists, spec.Name)
	}
	b.children[spec.Name] = child
	b.mu.Unlock()

	return child, nil
}

// UpdateBudget adjusts this Box's budget while preserving parent and child conservation invariants.
func (b *Box) UpdateBudget(newBudget budget.Budget) error {
	if err := newBudget.Validate(); err != nil {
		return err
	}

	cur := b.pool.Total()
	if b.parent != nil {
		// Reserve any additional resources from parent first.
		var add budget.Budget
		if newBudget.MemoryBytes > cur.MemoryBytes {
			add.MemoryBytes = newBudget.MemoryBytes - cur.MemoryBytes
		}
		if newBudget.CPUMilli > cur.CPUMilli {
			add.CPUMilli = newBudget.CPUMilli - cur.CPUMilli
		}
		if add.MemoryBytes > 0 || add.CPUMilli > 0 {
			if err := b.parent.pool.AllocateDelta(add.MemoryBytes, add.CPUMilli); err != nil {
				return err
			}
			if err := b.pool.Resize(newBudget); err != nil {
				b.parent.pool.Release(add)
				return err
			}
		} else {
			if err := b.pool.Resize(newBudget); err != nil {
				return err
			}
		}

		// Release any shrunk resources back to parent.
		var rel budget.Budget
		if cur.MemoryBytes > newBudget.MemoryBytes {
			rel.MemoryBytes = cur.MemoryBytes - newBudget.MemoryBytes
		}
		if cur.CPUMilli > newBudget.CPUMilli {
			rel.CPUMilli = cur.CPUMilli - newBudget.CPUMilli
		}
		if rel.MemoryBytes > 0 || rel.CPUMilli > 0 {
			b.parent.pool.Release(rel)
		}
		return nil
	}

	return b.pool.Resize(newBudget)
}

// Kill terminates this Box and cascades teardown to all descendants, reclaiming resources to its parent.
func (b *Box) Kill() error {
	b.mu.Lock()
	if b.state == StateStopped {
		b.mu.Unlock()
		return nil
	}
	b.state = StateStopped
	children := make([]*Box, 0, len(b.children))
	for _, c := range b.children {
		children = append(children, c)
	}
	proc := b.proc
	parent := b.parent
	name := b.name
	ownTotal := b.pool.Total()
	b.mu.Unlock()

	var firstErr error
	for _, c := range children {
		if err := c.Kill(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if proc != nil {
		if err := proc.Kill(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if parent != nil {
		parent.mu.Lock()
		delete(parent.children, name)
		parent.mu.Unlock()
		parent.pool.Release(ownTotal)
	}
	return firstErr
}

// Status renders a Plan 9-style key=value snapshot of this Box.
func (b *Box) Status() string {
	b.mu.RLock()
	name := b.name
	state := b.state
	cmd := strings.Join(b.command, " ")
	rootFS := b.rootFS
	childCount := len(b.children)
	pid := 0
	if b.proc != nil {
		pid = b.proc.PID()
	}
	b.mu.RUnlock()

	tot := b.pool.Total()
	avail := b.pool.Available()
	var sb strings.Builder
	fmt.Fprintf(&sb, "name=%s\n", name)
	fmt.Fprintf(&sb, "path=%s\n", b.Path())
	fmt.Fprintf(&sb, "state=%s\n", state)
	fmt.Fprintf(&sb, "pid=%d\n", pid)
	fmt.Fprintf(&sb, "mem=%s\n", budget.FormatMemory(tot.MemoryBytes))
	fmt.Fprintf(&sb, "cpu=%s\n", budget.FormatCPU(tot.CPUMilli))
	fmt.Fprintf(&sb, "avail_mem=%s\n", budget.FormatMemory(avail.MemoryBytes))
	fmt.Fprintf(&sb, "avail_cpu=%s\n", budget.FormatCPU(avail.CPUMilli))
	fmt.Fprintf(&sb, "children=%d\n", childCount)
	if rootFS != "" {
		fmt.Fprintf(&sb, "rootfs=%s\n", rootFS)
	}
	if cmd != "" {
		fmt.Fprintf(&sb, "cmd=%s\n", cmd)
	}
	return sb.String()
}

// ExecCtl parses and executes a Plan 9 control command written to /ctl:
//   - spawn <name> mem=<size> cpu=<quota> [rootfs=<path>] [cmd=<exec args...>]
//   - limit [mem=<size>] [cpu=<quota>]
//   - kill
func (b *Box) ExecCtl(line string) (string, error) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return "", fmt.Errorf("%w: empty command", ErrInvalidCommand)
	}
	fields := strings.Fields(trimmed)
	verb := fields[0]

	switch verb {
	case "kill":
		if err := b.Kill(); err != nil {
			return "", err
		}
		return "ok\n", nil

	case "spawn":
		if len(fields) < 2 {
			return "", fmt.Errorf("%w: usage: spawn <name> mem=<size> cpu=<quota> [rootfs=<path>] [cmd=<...>]", ErrInvalidCommand)
		}
		spec := Spec{Name: fields[1]}
		for i := 2; i < len(fields); i++ {
			tok := fields[i]
			switch {
			case strings.HasPrefix(tok, "mem="):
				v, err := budget.ParseMemory(strings.TrimPrefix(tok, "mem="))
				if err != nil {
					return "", err
				}
				spec.Budget.MemoryBytes = v
			case strings.HasPrefix(tok, "cpu="):
				v, err := budget.ParseCPU(strings.TrimPrefix(tok, "cpu="))
				if err != nil {
					return "", err
				}
				spec.Budget.CPUMilli = v
			case strings.HasPrefix(tok, "rootfs="):
				spec.RootFS = strings.TrimPrefix(tok, "rootfs=")
			case strings.HasPrefix(tok, "cmd="):
				first := strings.TrimPrefix(tok, "cmd=")
				if first != "" {
					spec.Command = append(spec.Command, first)
				}
				spec.Command = append(spec.Command, fields[i+1:]...)
				i = len(fields) // consume remainder as command args
			default:
				return "", fmt.Errorf("%w: unknown spawn argument %q", ErrInvalidCommand, tok)
			}
		}
		child, err := b.SpawnChild(spec)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("spawned %s\n", child.Path()), nil

	case "limit":
		cur := b.Budget()
		updated := cur
		changed := false
		for _, tok := range fields[1:] {
			switch {
			case strings.HasPrefix(tok, "mem="):
				v, err := budget.ParseMemory(strings.TrimPrefix(tok, "mem="))
				if err != nil {
					return "", err
				}
				updated.MemoryBytes = v
				changed = true
			case strings.HasPrefix(tok, "cpu="):
				v, err := budget.ParseCPU(strings.TrimPrefix(tok, "cpu="))
				if err != nil {
					return "", err
				}
				updated.CPUMilli = v
				changed = true
			default:
				return "", fmt.Errorf("%w: unknown limit argument %q", ErrInvalidCommand, tok)
			}
		}
		if !changed {
			return "", fmt.Errorf("%w: usage: limit [mem=<size>] [cpu=<quota>]", ErrInvalidCommand)
		}
		if err := b.UpdateBudget(updated); err != nil {
			return "", err
		}
		return "ok\n", nil

	default:
		return "", fmt.Errorf("%w: unknown verb %q", ErrInvalidCommand, verb)
	}
}
