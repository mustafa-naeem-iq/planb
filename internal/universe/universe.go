package universe

import (
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"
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

// Usage represents live dynamic resource consumption for a Universe (self + all descendants).
type Usage struct {
	MemoryBytes uint64
	CPUUsec     uint64
}

// UsageReader is optionally implemented by a Spawner to expose live kernel usage metrics.
type UsageReader interface {
	Usage(cgroupPath string) (Usage, error)
}

// Spec defines the parameters for spawning a child Universe.
type Spec struct {
	Name       string
	Command    []string
	RootFS     string
	Package    string
	LowerDir   string
	UpperDir   string
	WorkDir    string
	NetMode    string
	CgroupPath string
	Self       *Universe
}

// Process represents an OS-level process owned by a Universe.
type Process interface {
	PID() int
	Kill() error
}

// ConsoleProvider is optionally implemented by a Process that exposes a live TTY/console stream.
type ConsoleProvider interface {
	Console() Console
}

// Spawner isolates platform-specific process/namespace creation (Linux vs dry-run/stub).
type Spawner interface {
	Spawn(spec Spec) (Process, error)
}

// Universe is a recursive, dynamic App/OS hybrid node in the PlanB tree.
type Universe struct {
	mu       sync.RWMutex
	name     string
	state    State
	killed   bool
	command  []string
	rootFS   string
	pkg      string
	upperDir string
	netMode  string
	parent   *Universe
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

// FormatBytes formats a byte count concisely (e.g. 0B, 512K, 30M, 1.5G).
func FormatBytes(b uint64) string {
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case b >= gib:
		if b%gib == 0 {
			return fmt.Sprintf("%dG", b/gib)
		}
		return fmt.Sprintf("%.1fG", float64(b)/float64(gib))
	case b >= mib:
		if b%mib == 0 {
			return fmt.Sprintf("%dM", b/mib)
		}
		return fmt.Sprintf("%.1fM", float64(b)/float64(mib))
	case b >= kib:
		if b%kib == 0 {
			return fmt.Sprintf("%dK", b/kib)
		}
		return fmt.Sprintf("%.1fK", float64(b)/float64(kib))
	default:
		return fmt.Sprintf("%dB", b)
	}
}

// NewRoot creates the top-level Universe.
func NewRoot(name string, spawner Spawner) (*Universe, error) {
	if err := validateName(name); err != nil {
		return nil, err
	}
	return &Universe{
		name:     name,
		state:    StateRunning,
		children: make(map[string]*Universe),
		services: make(map[string]string),
		spawner:  spawner,
	}, nil
}

// Name returns the immutable name of this Universe.
func (u *Universe) Name() string {
	return u.name
}

// Parent returns the immutable parent Universe, or nil for the root Universe.
func (u *Universe) Parent() *Universe {
	return u.parent
}

// Console returns the live console stream for this Universe, or nil if none is attached.
func (u *Universe) Console() Console {
	u.mu.RLock()
	proc := u.proc
	u.mu.RUnlock()
	if cp, ok := proc.(ConsoleProvider); ok {
		return cp.Console()
	}
	return nil
}

type doneChecker interface {
	Done() bool
}

func processDone(proc Process) bool {
	cp, ok := proc.(ConsoleProvider)
	if !ok {
		return false
	}
	dc, ok := cp.Console().(doneChecker)
	if !ok {
		return false
	}
	return dc.Done()
}

func (u *Universe) State() State {
	u.mu.RLock()
	state := u.state
	proc := u.proc
	u.mu.RUnlock()
	if state == StateRunning && processDone(proc) {
		return StateStopped
	}
	return state
}

// MarkStopped transitions this Universe to StateStopped immediately on process exit
// without tearing down children, console buffers, or overlayfs yet.
func (u *Universe) MarkStopped() {
	u.mu.Lock()
	u.state = StateStopped
	u.mu.Unlock()
}

func (u *Universe) PID() int {
	u.mu.RLock()
	defer u.mu.RUnlock()
	if u.proc == nil {
		return 0
	}
	return u.proc.PID()
}

func (u *Universe) Package() string {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.pkg
}

func (u *Universe) NetMode() string {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.netMode
}

func (u *Universe) UpperDir() string {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.upperDir
}

func (u *Universe) Command() []string {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return append([]string(nil), u.command...)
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

// Usage queries live dynamic memory and CPU consumption for this Universe and all its descendants.
func (u *Universe) Usage() Usage {
	if reader, ok := u.spawner.(UsageReader); ok {
		if got, err := reader.Usage(u.Path()); err == nil {
			return got
		}
	}
	return Usage{}
}

// UsageText formats live usage metrics for /usage over 9P2000.
func (u *Universe) UsageText() string {
	usg := u.Usage()
	return fmt.Sprintf("mem_bytes=%d\nmem=%s\ncpu_usec=%d\n",
		usg.MemoryBytes, FormatBytes(usg.MemoryBytes), usg.CPUUsec)
}

// SpawnChild creates a nested child Universe inside this Universe.
func (u *Universe) SpawnChild(spec Spec) (*Universe, error) {
	if err := validateName(spec.Name); err != nil {
		return nil, err
	}
	if spec.Package != "" {
		if err := validateName(spec.Package); err != nil {
			return nil, fmt.Errorf("%w: invalid package name %q", ErrInvalidName, spec.Package)
		}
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

	spawner := u.spawner
	cmdCopy := append([]string(nil), spec.Command...)
	child := &Universe{
		name:     spec.Name,
		state:    StateRunning,
		command:  cmdCopy,
		rootFS:   spec.RootFS,
		pkg:      spec.Package,
		upperDir: spec.UpperDir,
		netMode:  spec.NetMode,
		parent:   u,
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

// Kill terminates this Universe and cascades teardown to all descendants.
func (u *Universe) Kill() error {
	u.mu.Lock()
	if u.killed {
		u.mu.Unlock()
		return nil
	}
	u.killed = true
	u.state = StateStopped
	children := make([]*Universe, 0, len(u.children))
	for _, c := range u.children {
		children = append(children, c)
	}
	proc := u.proc
	parent := u.parent
	name := u.name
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
	upperDir := u.upperDir
	netMode := u.netMode
	childCount := len(u.children)
	proc := u.proc
	pid := 0
	if proc != nil {
		pid = proc.PID()
	}
	u.mu.RUnlock()
	if state == StateRunning && processDone(proc) {
		state = StateStopped
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "name=%s\n", name)
	fmt.Fprintf(&sb, "path=%s\n", u.Path())
	fmt.Fprintf(&sb, "state=%s\n", state)
	fmt.Fprintf(&sb, "pid=%d\n", pid)
	fmt.Fprintf(&sb, "sub=%d\n", childCount)
	if rootFS != "" {
		fmt.Fprintf(&sb, "rootfs=%s\n", rootFS)
	}
	if pkg != "" {
		fmt.Fprintf(&sb, "pkg=%s\n", pkg)
	}
	if upperDir != "" {
		fmt.Fprintf(&sb, "upper=%s\n", upperDir)
	}
	if netMode != "" {
		fmt.Fprintf(&sb, "net=%s\n", netMode)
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
//   - spawn <name> [pkg=<name>] [rootfs=<path>] [upper=<abs-path>] [net=none|host] [cmd=<exec args...>]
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
			return "", fmt.Errorf("%w: usage: spawn <name> [pkg=<name>] [rootfs=<path>] [cmd=<...>]", ErrInvalidCommand)
		}
		spec := Spec{Name: fields[1]}
		for i := 2; i < len(fields); i++ {
			tok := fields[i]
			switch {
			case strings.HasPrefix(tok, "pkg="):
				spec.Package = strings.TrimPrefix(tok, "pkg=")
			case strings.HasPrefix(tok, "rootfs="):
				spec.RootFS = strings.TrimPrefix(tok, "rootfs=")
			case strings.HasPrefix(tok, "upper="):
				raw := strings.TrimPrefix(tok, "upper=")
				if raw == "" || !filepath.IsAbs(raw) {
					return "", fmt.Errorf("%w: invalid upperdir %q", ErrInvalidCommand, raw)
				}
				cleaned := filepath.Clean(raw)
				trimmed := strings.TrimRight(raw, "/")
				if trimmed == "" {
					trimmed = "/"
				}
				if cleaned != trimmed {
					return "", fmt.Errorf("%w: uncleaned upperdir %q", ErrInvalidCommand, raw)
				}
				spec.UpperDir = cleaned
			case strings.HasPrefix(tok, "net="):
				mode := strings.TrimPrefix(tok, "net=")
				if mode != "none" && mode != "host" {
					return "", fmt.Errorf("%w: invalid net mode %q", ErrInvalidCommand, mode)
				}
				spec.NetMode = mode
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
