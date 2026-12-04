package universe_test

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"planb/internal/universe"
)

type fakeProc struct {
	pid    int
	killed bool
	mu     sync.Mutex
}

func (p *fakeProc) PID() int { return p.pid }
func (p *fakeProc) Kill() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.killed = true
	return nil
}

type fakeSpawner struct {
	mu      sync.Mutex
	nextPID int
	spawned map[string]*fakeProc
	usages  map[string]universe.Usage
	failOn  string
}

func newFakeSpawner() *fakeSpawner {
	return &fakeSpawner{
		nextPID: 100,
		spawned: make(map[string]*fakeProc),
		usages:  make(map[string]universe.Usage),
	}
}

func (s *fakeSpawner) Spawn(spec universe.Spec) (universe.Process, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if spec.Self == nil || spec.Self.Name() != spec.Name || spec.Self.Path() != spec.CgroupPath {
		return nil, errors.New("expected spec.Self populated before Spawner.Spawn")
	}
	if s.failOn != "" && spec.Name == s.failOn {
		return nil, errors.New("simulated spawn failure")
	}
	s.nextPID++
	p := &fakeProc{pid: s.nextPID}
	s.spawned[spec.CgroupPath] = p
	return p, nil
}

func (s *fakeSpawner) Usage(cgroupPath string) (universe.Usage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usages[cgroupPath], nil
}

func TestRecursiveUniverseNestingAndCascadeKill(t *testing.T) {
	spawner := newFakeSpawner()

	root, err := universe.NewRoot("root", spawner)
	if err != nil {
		t.Fatalf("NewRoot failed: %v", err)
	}

	rails, err := root.SpawnChild(universe.Spec{
		Name:    "rails",
		Command: []string{"/usr/bin/ruby", "server.rb"},
	})
	if err != nil {
		t.Fatalf("SpawnChild rails failed: %v", err)
	}
	if rails.Path() != "root/rails" {
		t.Fatalf("rails.Path() = %q, want root/rails", rails.Path())
	}

	py, err := rails.SpawnChild(universe.Spec{
		Name:    "python",
		Command: []string{"/usr/bin/python3", "worker.py"},
	})
	if err != nil {
		t.Fatalf("SpawnChild python failed: %v", err)
	}
	if py.Path() != "root/rails/python" {
		t.Fatalf("py.Path() = %q, want root/rails/python", py.Path())
	}

	// Kill rails -> must cascade kill python and remove rails from root
	if err := rails.Kill(); err != nil {
		t.Fatalf("rails.Kill failed: %v", err)
	}
	if !spawner.spawned["root/rails/python"].killed {
		t.Fatalf("expected descendant python process to be cascade-killed")
	}
	if !spawner.spawned["root/rails"].killed {
		t.Fatalf("expected rails process to be killed")
	}
	if _, exists := root.Child("rails"); exists {
		t.Fatalf("expected rails to be removed from root children after Kill")
	}
}

func TestSpawnFailureRollsBackChildRegistration(t *testing.T) {
	spawner := newFakeSpawner()
	spawner.failOn = "broken"

	root, err := universe.NewRoot("root", spawner)
	if err != nil {
		t.Fatalf("NewRoot failed: %v", err)
	}

	_, err = root.SpawnChild(universe.Spec{
		Name:    "broken",
		Command: []string{"/bin/false"},
	})
	if err == nil {
		t.Fatalf("expected spawn error")
	}
	if _, exists := root.Child("broken"); exists {
		t.Fatalf("failed spawn left child registered")
	}
}

func TestExecCtlProtocol(t *testing.T) {
	spawner := newFakeSpawner()
	root, err := universe.NewRoot("root", spawner)
	if err != nil {
		t.Fatalf("NewRoot failed: %v", err)
	}

	if _, err := root.ExecCtl("spawn nano cmd=/usr/bin/nano notes.txt"); err != nil {
		t.Fatalf("ExecCtl spawn failed: %v", err)
	}

	nanoUni, ok := root.Child("nano")
	if !ok {
		t.Fatalf("expected child 'nano' to exist")
	}
	if !strings.Contains(nanoUni.Status(), "name=nano") || !strings.Contains(nanoUni.Status(), "state=running") {
		t.Fatalf("unexpected nano status:\n%s", nanoUni.Status())
	}

	// Recursive nano inside nano via ctl!
	if _, err := nanoUni.ExecCtl("spawn nano2 cmd=/usr/bin/nano inner.txt"); err != nil {
		t.Fatalf("ExecCtl nested spawn failed: %v", err)
	}
	if _, ok := nanoUni.Child("nano2"); !ok {
		t.Fatalf("expected nested child 'nano2' inside 'nano'")
	}

	// Kill nano via ctl
	if _, err := nanoUni.ExecCtl("kill"); err != nil {
		t.Fatalf("ExecCtl kill failed: %v", err)
	}
	if _, ok := root.Child("nano"); ok {
		t.Fatalf("expected nano removed after ctl kill")
	}
}

func TestExecCtlQuotedArgsAndPackage(t *testing.T) {
	spawner := newFakeSpawner()
	root, err := universe.NewRoot("root", spawner)
	if err != nil {
		t.Fatalf("NewRoot failed: %v", err)
	}

	if _, err := root.ExecCtl(`spawn py pkg=python cmd=python3 -c 'print(40+2)'`); err != nil {
		t.Fatalf("ExecCtl quoted spawn failed: %v", err)
	}
	py, ok := root.Child("py")
	if !ok {
		t.Fatalf("expected child 'py' to exist")
	}
	if py.Package() != "python" {
		t.Fatalf("py.Package() = %q, want python", py.Package())
	}
	wantCmd := []string{"python3", "-c", "print(40+2)"}
	gotCmd := py.Command()
	if len(gotCmd) != len(wantCmd) {
		t.Fatalf("py.Command() = %#v, want %#v", gotCmd, wantCmd)
	}
	for i := range wantCmd {
		if gotCmd[i] != wantCmd[i] {
			t.Fatalf("py.Command()[%d] = %q, want %q", i, gotCmd[i], wantCmd[i])
		}
	}
	if !strings.Contains(py.Status(), "pkg=python\n") {
		t.Fatalf("expected Status() to contain pkg=python, got:\n%s", py.Status())
	}

	if _, err := root.ExecCtl(`spawn sh1 cmd=/bin/sh -c "echo \"hello world\""`); err != nil {
		t.Fatalf("ExecCtl double-quoted spawn failed: %v", err)
	}
	sh1, ok := root.Child("sh1")
	if !ok {
		t.Fatalf("expected child 'sh1' to exist")
	}
	wantSh := []string{"/bin/sh", "-c", `echo "hello world"`}
	gotSh := sh1.Command()
	if len(gotSh) != len(wantSh) || gotSh[0] != wantSh[0] || gotSh[1] != wantSh[1] || gotSh[2] != wantSh[2] {
		t.Fatalf("sh1.Command() = %#v, want %#v", gotSh, wantSh)
	}

	if _, err := root.ExecCtl(`spawn bad cmd=python3 -c 'unterminated`); !errors.Is(err, universe.ErrInvalidCommand) {
		t.Fatalf("expected ErrInvalidCommand on unterminated quote, got %v", err)
	}
}

func TestUniverseDynamicUsage(t *testing.T) {
	spawner := newFakeSpawner()
	spawner.usages["root/outer"] = universe.Usage{MemoryBytes: 30 * 1024 * 1024, CPUUsec: 12500}
	spawner.usages["root/outer/inner"] = universe.Usage{MemoryBytes: 20 * 1024 * 1024, CPUUsec: 8000}

	root, err := universe.NewRoot("root", spawner)
	if err != nil {
		t.Fatalf("NewRoot: %v", err)
	}
	outer, err := root.SpawnChild(universe.Spec{Name: "outer", Command: []string{"python3"}})
	if err != nil {
		t.Fatalf("SpawnChild outer: %v", err)
	}
	inner, err := outer.SpawnChild(universe.Spec{Name: "inner", Command: []string{"python3"}})
	if err != nil {
		t.Fatalf("SpawnChild inner: %v", err)
	}

	if got := outer.Usage(); got.MemoryBytes != 30*1024*1024 || got.CPUUsec != 12500 {
		t.Fatalf("outer.Usage() = %+v", got)
	}
	if got := inner.Usage(); got.MemoryBytes != 20*1024*1024 || got.CPUUsec != 8000 {
		t.Fatalf("inner.Usage() = %+v", got)
	}
	txt := outer.UsageText()
	if !strings.Contains(txt, "mem_bytes=31457280\n") || !strings.Contains(txt, "mem=30M\n") || !strings.Contains(txt, "cpu_usec=12500\n") {
		t.Fatalf("unexpected UsageText:\n%s", txt)
	}
}

func TestParseStatusPID(t *testing.T) {
	pid, err := universe.ParseStatusPID("name=py\nstate=running\npid=2391\n")
	if err != nil || pid != 2391 {
		t.Fatalf("ParseStatusPID valid = (%d, %v), want (2391, nil)", pid, err)
	}
	if _, err := universe.ParseStatusPID("name=py\nstate=stopped\npid=2391\n"); err == nil {
		t.Fatalf("expected error for stopped universe")
	}
	if _, err := universe.ParseStatusPID("name=root\nstate=running\npid=0\n"); err == nil {
		t.Fatalf("expected error for pid=0")
	}
}
