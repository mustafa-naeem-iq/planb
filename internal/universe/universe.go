package universe

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"planb/internal/budget"
)

var (
	ErrInvalidName    = errors.New("universe: invalid universe name")
	ErrAlreadyExists  = errors.New("universe: child universe already exists")
	ErrNotRunning     = errors.New("universe: universe is not running")
	ErrInvalidCommand = errors.New("universe: invalid ctl command")
)

type State string

const (
	StateRunning State = "running"
	StateStopped State = "stopped"
)

// Spec defines the parameters for spawning a child Universe.
type Spec struct {
	Name       string
	Command    []string
	RootFS     string
	Budget     budget.Budget
	CgroupPath string
}

// Process represents an OS-level process owned by a Universe.
type Process interface {
	PID() int
	Kill() error
}

// Spawner isolates platform-specific process/namespace creation (Linux vs mock/stub).
type Spawner interface {
	Spawn(spec Spec) (Process, error)
}

// Universe is a recursive, resource-budgeted App/OS hybrid node in the PlanB tree.
type Universe struct {
	mu       sync.RWMutex
	name     string
	state    State
	command  []string
	rootFS   string
	parent   *Universe
	pool     *budget.Pool
	children map[string]*Universe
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

// NewRoot creates the top-level Universe owning the entire resource budget.
func NewRoot(name string, total budget.Budget, spawner Spawner) (*Universe, error) {
	if err := validateName(name); err != nil {
		return nil, err
	}
	pool, err := budget.NewPool(total)
	if err != nil {
		return nil, err
	}
	return &Universe{
		name:     name,
		state:    StateRunning,
		pool:     pool,
		children: make(map[string]*Universe),
		services: make(map[string]string),
		spawner:  spawner,
	}, nil
}

// Name returns the immutable name of this Universe.
func (u *Universe) Name() string {
	return u.name
}

func (u *Universe) State() State {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.state
}

func (u *Universe) PID() int {
	u.mu.RLock()
	defer u.mu.RUnlock()
	if u.proc == nil {
		return 0
	}
	return u.proc.PID()
}

func (u *Universe) Path() string {
	var parts []string
	for cur := u; cur != nil; cur = cur.parent {
		parts = append(parts, cur.Name())
	}
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return strings.Join(parts, "/")
}

func (u *Universe) Budget() budget.Budget    { return u.pool.Total() }
func (u *Universe) Allocated() budget.Budget { return u.pool.Allocated() }
func (u *Universe) Available() budget.Budget { return u.pool.Available() }

func (u *Universe) Child(name string) (*Universe, bool) {
	u.mu.RLock()
	defer u.mu.RUnlock()
	c, ok := u.children[name]
	return c, ok
}

func (u *Universe) Children() []*Universe {
	u.mu.RLock()
	defer u.mu.RUnlock()
	out := make([]*Universe, 0, len(u.children))
	for _, c := range u.children {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out
}

func (u *Universe) RegisterService(name, endpoint string) error {
	if err := validateName(name); err != nil {
		return err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.state != StateRunning {
		return ErrNotRunning
	}
	u.services[name] = endpoint
	return nil
}

func (u *Universe) Services() map[string]string {
	u.mu.RLock()
	defer u.mu.RUnlock()
	cp := make(map[string]string, len(u.services))
	for k, v := range u.services {
		cp[k] = v
	}
	return cp
}

// SpawnChild carves spec.Budget from this Universe's remaining budget and creates a nested child Universe.
func (u *Universe) SpawnChild(spec Spec) (*Universe, error) {
	if err := validateName(spec.Name); err != nil {
		return nil, err
	}
	if err := spec.Budget.Validate(); err != nil {
		return nil, err
	}

	u.mu.Lock()
	if u.state != StateRunning {
		u.mu.Unlock()
		return nil, ErrNotRunning
	}
	if _, exists := u.children[spec.Name]; exists {
		u.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrAlreadyExists, spec.Name)
	}
	if err := u.pool.Allocate(spec.Budget); err != nil {
		u.mu.Unlock()
		return nil, err
	}

	childPool, err := budget.NewPool(spec.Budget)
	if err != nil {
		u.pool.Release(spec.Budget)
		u.mu.Unlock()
		return nil, err
	}

	spawner := u.spawner
	u.mu.Unlock()

	spec.CgroupPath = u.Path() + "/" + spec.Name

	var proc Process
	if spawner != nil && len(spec.Command) > 0 {
		proc, err = spawner.Spawn(spec)
		if err != nil {
			u.pool.Release(spec.Budget)
			return nil, err
		}
	}

	cmdCopy := append([]string(nil), spec.Command...)
	child := &Universe{
		name:     spec.Name,
		state:    StateRunning,
		command:  cmdCopy,
		rootFS:   spec.RootFS,
		parent:   u,
		pool:     childPool,
		children: make(map[string]*Universe),
		services: make(map[string]string),
		proc:     proc,
		spawner:  spawner,
	}

	u.mu.Lock()
	if u.state != StateRunning {
		u.mu.Unlock()
		if proc != nil {
			_ = proc.Kill()
		}
		u.pool.Release(spec.Budget)
		return nil, ErrNotRunning
	}
	if _, exists := u.children[spec.Name]; exists {
		u.mu.Unlock()
		if proc != nil {
			_ = proc.Kill()
		}
		u.pool.Release(spec.Budget)
		return nil, fmt.Errorf("%w: %s", ErrAlreadyExists, spec.Name)
	}
	u.children[spec.Name] = child
	u.mu.Unlock()

	return child, nil
}

// UpdateBudget adjusts this Universe's budget while preserving parent and child conservation invariants.
func (u *Universe) UpdateBudget(newBudget budget.Budget) error {
	if err := newBudget.Validate(); err != nil {
		return err
	}

	cur := u.pool.Total()
	if u.parent != nil {
		var add budget.Budget
		if newBudget.MemoryBytes > cur.MemoryBytes {
			add.MemoryBytes = newBudget.MemoryBytes - cur.MemoryBytes
		}
		if newBudget.CPUMilli > cur.CPUMilli {
			add.CPUMilli = newBudget.CPUMilli - cur.CPUMilli
		}
		if add.MemoryBytes > 0 || add.CPUMilli > 0 {
			if err := u.parent.pool.AllocateDelta(add.MemoryBytes, add.CPUMilli); err != nil {
				return err
			}
			if err := u.pool.Resize(newBudget); err != nil {
				u.parent.pool.Release(add)
				return err
			}
		} else {
			if err := u.pool.Resize(newBudget); err != nil {
				return err
			}
		}

		var rel budget.Budget
		if cur.MemoryBytes > newBudget.MemoryBytes {
			rel.MemoryBytes = cur.MemoryBytes - newBudget.MemoryBytes
		}
		if cur.CPUMilli > newBudget.CPUMilli {
			rel.CPUMilli = cur.CPUMilli - newBudget.CPUMilli
		}
		if rel.MemoryBytes > 0 || rel.CPUMilli > 0 {
			u.parent.pool.Release(rel)
		}
		return nil
	}

	return u.pool.Resize(newBudget)
}

// Kill terminates this Universe and cascades teardown to all descendants, reclaiming resources to its parent.
func (u *Universe) Kill() error {
	u.mu.Lock()
	if u.state == StateStopped {
		u.mu.Unlock()
		return nil
	}
	u.state = StateStopped
	children := make([]*Universe, 0, len(u.children))
	for _, c := range u.children {
		children = append(children, c)
	}
	proc := u.proc
	parent := u.parent
	name := u.name
	ownTotal := u.pool.Total()
	u.mu.Unlock()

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

// Status renders a Plan 9-style key=value snapshot of this Universe.
func (u *Universe) Status() string {
	u.mu.RLock()
	name := u.name
	state := u.state
	cmd := strings.Join(u.command, " ")
	rootFS := u.rootFS
	childCount := len(u.children)
	pid := 0
	if u.proc != nil {
		pid = u.proc.PID()
	}
	u.mu.RUnlock()

	tot := u.pool.Total()
	avail := u.pool.Available()
	var sb strings.Builder
	fmt.Fprintf(&sb, "name=%s\n", name)
	fmt.Fprintf(&sb, "path=%s\n", u.Path())
	fmt.Fprintf(&sb, "state=%s\n", state)
	fmt.Fprintf(&sb, "pid=%d\n", pid)
	fmt.Fprintf(&sb, "mem=%s\n", budget.FormatMemory(tot.MemoryBytes))
	fmt.Fprintf(&sb, "cpu=%s\n", budget.FormatCPU(tot.CPUMilli))
	fmt.Fprintf(&sb, "avail_mem=%s\n", budget.FormatMemory(avail.MemoryBytes))
	fmt.Fprintf(&sb, "avail_cpu=%s\n", budget.FormatCPU(avail.CPUMilli))
	fmt.Fprintf(&sb, "universes=%d\n", childCount)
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
func (u *Universe) ExecCtl(line string) (string, error) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return "", fmt.Errorf("%w: empty command", ErrInvalidCommand)
	}
	fields := strings.Fields(trimmed)
	verb := fields[0]

	switch verb {
	case "kill":
		if err := u.Kill(); err != nil {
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
				i = len(fields)
			default:
				return "", fmt.Errorf("%w: unknown spawn argument %q", ErrInvalidCommand, tok)
			}
		}
		child, err := u.SpawnChild(spec)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("spawned %s\n", child.Path()), nil

	case "limit":
		cur := u.Budget()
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
		if err := u.UpdateBudget(updated); err != nil {
			return "", err
		}
		return "ok\n", nil

	default:
		return "", fmt.Errorf("%w: unknown verb %q", ErrInvalidCommand, verb)
	}
}
