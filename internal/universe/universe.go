package universe

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"planb/internal/alloc"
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
	Package    string
	Resources  alloc.Resources
	CgroupPath string
	Self       *Universe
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
	pkg      string
	parent   *Universe
	alloc    *alloc.Allocator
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

// NewRoot creates the top-level Universe owning the entire resource allocation.
func NewRoot(name string, total alloc.Resources, spawner Spawner) (*Universe, error) {
	if err := validateName(name); err != nil {
		return nil, err
	}
	allocator, err := alloc.New(total)
	if err != nil {
		return nil, err
	}
	return &Universe{
		name:     name,
		state:    StateRunning,
		alloc:    allocator,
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

func (u *Universe) Resources() alloc.Resources { return u.alloc.Total() }
func (u *Universe) Allocated() alloc.Resources { return u.alloc.Allocated() }
func (u *Universe) Available() alloc.Resources { return u.alloc.Available() }

func (u *Universe) Package() string {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.pkg
}

func (u *Universe) Command() []string {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return append([]string(nil), u.command...)
}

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

// SpawnChild carves spec.Resources from this Universe's allocator and creates a nested child Universe.
func (u *Universe) SpawnChild(spec Spec) (*Universe, error) {
	if err := validateName(spec.Name); err != nil {
		return nil, err
	}
	if spec.Package != "" {
		if err := validateName(spec.Package); err != nil {
			return nil, fmt.Errorf("%w: invalid package name %q", ErrInvalidName, spec.Package)
		}
	}
	if err := spec.Resources.Validate(); err != nil {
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
	if err := u.alloc.Allocate(spec.Resources); err != nil {
		u.mu.Unlock()
		return nil, err
	}

	childAlloc, err := alloc.New(spec.Resources)
	if err != nil {
		u.alloc.Release(spec.Resources)
		u.mu.Unlock()
		return nil, err
	}

	spawner := u.spawner
	cmdCopy := append([]string(nil), spec.Command...)
	child := &Universe{
		name:     spec.Name,
		state:    StateRunning,
		command:  cmdCopy,
		rootFS:   spec.RootFS,
		pkg:      spec.Package,
		parent:   u,
		alloc:    childAlloc,
		children: make(map[string]*Universe),
		services: make(map[string]string),
		spawner:  spawner,
	}
	u.children[spec.Name] = child
	u.mu.Unlock()

	spec.Self = child
	spec.CgroupPath = child.Path()

	if spawner != nil && len(spec.Command) > 0 {
		proc, err := spawner.Spawn(spec)
		if err != nil {
			u.mu.Lock()
			if u.children[spec.Name] == child {
				delete(u.children, spec.Name)
			}
			u.mu.Unlock()

			child.mu.Lock()
			child.state = StateStopped
			child.mu.Unlock()

			u.alloc.Release(spec.Resources)
			return nil, err
		}

		child.mu.Lock()
		stopped := child.state != StateRunning
		if !stopped {
			child.proc = proc
		}
		child.mu.Unlock()
		if stopped && proc != nil {
			_ = proc.Kill()
			return nil, ErrNotRunning
		}
	}

	return child, nil
}

// UpdateResources adjusts this Universe's resource limits while preserving parent and child conservation invariants.
func (u *Universe) UpdateResources(newRes alloc.Resources) error {
	if err := newRes.Validate(); err != nil {
		return err
	}

	cur := u.alloc.Total()
	if u.parent != nil {
		var add alloc.Resources
		if newRes.MemoryBytes > cur.MemoryBytes {
			add.MemoryBytes = newRes.MemoryBytes - cur.MemoryBytes
		}
		if newRes.CPUMilli > cur.CPUMilli {
			add.CPUMilli = newRes.CPUMilli - cur.CPUMilli
		}
		if add.MemoryBytes > 0 || add.CPUMilli > 0 {
			if err := u.parent.alloc.AllocateDelta(add.MemoryBytes, add.CPUMilli); err != nil {
				return err
			}
			if err := u.alloc.Resize(newRes); err != nil {
				u.parent.alloc.Release(add)
				return err
			}
		} else {
			if err := u.alloc.Resize(newRes); err != nil {
				return err
			}
		}

		var rel alloc.Resources
		if cur.MemoryBytes > newRes.MemoryBytes {
			rel.MemoryBytes = cur.MemoryBytes - newRes.MemoryBytes
		}
		if cur.CPUMilli > newRes.CPUMilli {
			rel.CPUMilli = cur.CPUMilli - newRes.CPUMilli
		}
		if rel.MemoryBytes > 0 || rel.CPUMilli > 0 {
			u.parent.alloc.Release(rel)
		}
		return nil
	}

	return u.alloc.Resize(newRes)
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
	ownTotal := u.alloc.Total()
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
		parent.alloc.Release(ownTotal)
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
	pkg := u.pkg
	childCount := len(u.children)
	pid := 0
	if u.proc != nil {
		pid = u.proc.PID()
	}
	u.mu.RUnlock()

	tot := u.alloc.Total()
	avail := u.alloc.Available()
	var sb strings.Builder
	fmt.Fprintf(&sb, "name=%s\n", name)
	fmt.Fprintf(&sb, "path=%s\n", u.Path())
	fmt.Fprintf(&sb, "state=%s\n", state)
	fmt.Fprintf(&sb, "pid=%d\n", pid)
	fmt.Fprintf(&sb, "mem=%s\n", alloc.FormatMemory(tot.MemoryBytes))
	fmt.Fprintf(&sb, "cpu=%s\n", alloc.FormatCPU(tot.CPUMilli))
	fmt.Fprintf(&sb, "avail_mem=%s\n", alloc.FormatMemory(avail.MemoryBytes))
	fmt.Fprintf(&sb, "avail_cpu=%s\n", alloc.FormatCPU(avail.CPUMilli))
	fmt.Fprintf(&sb, "universes=%d\n", childCount)
	if rootFS != "" {
		fmt.Fprintf(&sb, "rootfs=%s\n", rootFS)
	}
	if pkg != "" {
		fmt.Fprintf(&sb, "pkg=%s\n", pkg)
	}
	if cmd != "" {
		fmt.Fprintf(&sb, "cmd=%s\n", cmd)
	}
	return sb.String()
}

// ParseStatusPID extracts and validates the PID from a /status snapshot.
func ParseStatusPID(status string) (int, error) {
	var state string
	var pid int
	for _, line := range strings.Split(status, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch k {
		case "state":
			state = v
		case "pid":
			n, err := strconv.Atoi(v)
			if err == nil {
				pid = n
			}
		}
	}
	if state != string(StateRunning) {
		return 0, fmt.Errorf("%w (state=%q)", ErrNotRunning, state)
	}
	if pid <= 0 {
		return 0, fmt.Errorf("universe: no running OS process (pid=%d)", pid)
	}
	return pid, nil
}

// ExecCtl parses and executes a Plan 9 control command written to /ctl:
//   - spawn <name> mem=<size> cpu=<quota> [pkg=<name>] [rootfs=<path>] [cmd=<exec args...>]
//   - limit [mem=<size>] [cpu=<quota>]
//   - kill
func (u *Universe) ExecCtl(line string) (string, error) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return "", fmt.Errorf("%w: empty command", ErrInvalidCommand)
	}
	fields, err := splitCtlFields(trimmed)
	if err != nil {
		return "", err
	}
	if len(fields) == 0 {
		return "", fmt.Errorf("%w: empty command", ErrInvalidCommand)
	}
	verb := fields[0]

	switch verb {
	case "kill":
		if err := u.Kill(); err != nil {
			return "", err
		}
		return "ok\n", nil

	case "spawn":
		if len(fields) < 2 {
			return "", fmt.Errorf("%w: usage: spawn <name> mem=<size> cpu=<quota> [pkg=<name>] [rootfs=<path>] [cmd=<...>]", ErrInvalidCommand)
		}
		spec := Spec{Name: fields[1]}
		for i := 2; i < len(fields); i++ {
			tok := fields[i]
			switch {
			case strings.HasPrefix(tok, "mem="):
				v, err := alloc.ParseMemory(strings.TrimPrefix(tok, "mem="))
				if err != nil {
					return "", err
				}
				spec.Resources.MemoryBytes = v
			case strings.HasPrefix(tok, "cpu="):
				v, err := alloc.ParseCPU(strings.TrimPrefix(tok, "cpu="))
				if err != nil {
					return "", err
				}
				spec.Resources.CPUMilli = v
			case strings.HasPrefix(tok, "pkg="):
				spec.Package = strings.TrimPrefix(tok, "pkg=")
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
		cur := u.Resources()
		updated := cur
		changed := false
		for _, tok := range fields[1:] {
			switch {
			case strings.HasPrefix(tok, "mem="):
				v, err := alloc.ParseMemory(strings.TrimPrefix(tok, "mem="))
				if err != nil {
					return "", err
				}
				updated.MemoryBytes = v
				changed = true
			case strings.HasPrefix(tok, "cpu="):
				v, err := alloc.ParseCPU(strings.TrimPrefix(tok, "cpu="))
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
		if err := u.UpdateResources(updated); err != nil {
			return "", err
		}
		return "ok\n", nil

	default:
		return "", fmt.Errorf("%w: unknown verb %q", ErrInvalidCommand, verb)
	}
}

func splitCtlFields(s string) ([]string, error) {
	var fields []string
	var cur strings.Builder
	inToken := false
	inSingle := false
	inDouble := false

	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case inSingle:
			if r == '\'' {
				inSingle = false
			} else {
				cur.WriteRune(r)
			}
		case inDouble:
			if r == '"' {
				inDouble = false
			} else if r == '\\' && i+1 < len(runes) && (runes[i+1] == '"' || runes[i+1] == '\\') {
				i++
				cur.WriteRune(runes[i])
			} else {
				cur.WriteRune(r)
			}
		default:
			if unicode.IsSpace(r) {
				if inToken {
					fields = append(fields, cur.String())
					cur.Reset()
					inToken = false
				}
				continue
			}
			inToken = true
			switch r {
			case '\'':
				inSingle = true
			case '"':
				inDouble = true
			case '\\':
				if i+1 >= len(runes) {
					return nil, fmt.Errorf("%w: trailing backslash", ErrInvalidCommand)
				}
				i++
				cur.WriteRune(runes[i])
			default:
				cur.WriteRune(r)
			}
		}
	}

	if inSingle || inDouble {
		return nil, fmt.Errorf("%w: unterminated quote", ErrInvalidCommand)
	}
	if inToken {
		fields = append(fields, cur.String())
	}
	return fields, nil
}
