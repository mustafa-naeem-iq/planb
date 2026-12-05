package universe_test

import (
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mustafa-naeem-iq/planb/internal/universe"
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

type consoleFakeProc struct {
	fakeProc
	cons universe.Console
}

func (p *consoleFakeProc) Console() universe.Console { return p.cons }

type consoleFakeSpawner struct {
	cons universe.Console
}

func (s *consoleFakeSpawner) Spawn(_ universe.Spec) (universe.Process, error) {
	return &consoleFakeProc{fakeProc: fakeProc{pid: 77}, cons: s.cons}, nil
}

func TestUniverseParentAndConsole(t *testing.T) {
	cs := universe.NewConsoleStream(nil, nil)
	defer cs.Close()

	root, err := universe.NewRoot("root", &consoleFakeSpawner{cons: cs})
	if err != nil {
		t.Fatalf("NewRoot: %v", err)
	}
	if root.Parent() != nil {
		t.Fatalf("expected root.Parent() == nil")
	}
	child, err := root.SpawnChild(universe.Spec{Name: "app", Command: []string{"/bin/sh"}})
	if err != nil {
		t.Fatalf("SpawnChild: %v", err)
	}
	if child.Parent() != root {
		t.Fatalf("expected child.Parent() == root")
	}
	if child.Console() != cs {
		t.Fatalf("expected child.Console() == cs")
	}
}

func TestUniverseConsoleDoneAndMarkStoppedKill(t *testing.T) {
	outR, outW := io.Pipe()
	inR, inW := io.Pipe()
	defer inR.Close()
	defer inW.Close()

	cs := universe.NewConsoleStream(&struct {
		io.Reader
		io.Writer
		io.Closer
	}{
		Reader: outR,
		Writer: inW,
		Closer: outR,
	}, nil)
	defer cs.Close()

	spawner := &consoleFakeSpawner{cons: cs}
	root, err := universe.NewRoot("root", spawner)
	if err != nil {
		t.Fatalf("NewRoot: %v", err)
	}
	child, err := root.SpawnChild(universe.Spec{Name: "app", Command: []string{"/bin/sh"}})
	if err != nil {
		t.Fatalf("SpawnChild: %v", err)
	}
	if child.State() != universe.StateRunning {
		t.Fatalf("initial State = %s, want running", child.State())
	}

	// Backend EOF must immediately flip State() and Status() to stopped even before Kill().
	_ = outW.Close()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if child.State() == universe.StateStopped {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if child.State() != universe.StateStopped {
		t.Fatalf("State after console EOF = %s, want stopped", child.State())
	}
	if !strings.Contains(child.Status(), "state=stopped\n") {
		t.Fatalf("Status after console EOF missing state=stopped:\n%s", child.Status())
	}

	// MarkStopped followed by Kill must still remove the child and tear down its process.
	child2, err := root.SpawnChild(universe.Spec{Name: "app2", Command: []string{"/bin/sh"}})
	if err != nil {
		t.Fatalf("SpawnChild app2: %v", err)
	}
	child2.MarkStopped()
	if child2.State() != universe.StateStopped {
		t.Fatalf("app2 State after MarkStopped = %s, want stopped", child2.State())
	}
	if err := child2.Kill(); err != nil {
		t.Fatalf("app2 Kill after MarkStopped: %v", err)
	}
	if _, ok := root.Child("app2"); ok {
		t.Fatalf("expected app2 removed from root after MarkStopped + Kill")
	}
}

func TestExecCtlNetMode(t *testing.T) {
	spawner := newFakeSpawner()
	root, err := universe.NewRoot("root", spawner)
	if err != nil {
		t.Fatalf("NewRoot failed: %v", err)
	}

	if _, err := root.ExecCtl(`spawn web net=host cmd=/bin/sh`); err != nil {
		t.Fatalf("ExecCtl net=host failed: %v", err)
	}
	web, ok := root.Child("web")
	if !ok {
		t.Fatalf("expected child 'web' to exist")
	}
	if web.NetMode() != "host" {
		t.Fatalf("web.NetMode() = %q, want host", web.NetMode())
	}
	if !strings.Contains(web.Status(), "net=host\n") {
		t.Fatalf("web.Status() missing net=host:\n%s", web.Status())
	}

	if _, err := root.ExecCtl(`spawn box net=none cmd=/bin/sh`); err != nil {
		t.Fatalf("ExecCtl net=none failed: %v", err)
	}
	box, ok := root.Child("box")
	if !ok {
		t.Fatalf("expected child 'box' to exist")
	}
	if box.NetMode() != "none" {
		t.Fatalf("box.NetMode() = %q, want none", box.NetMode())
	}
	if !strings.Contains(box.Status(), "net=none\n") {
		t.Fatalf("box.Status() missing net=none:\n%s", box.Status())
	}

	if _, err := root.ExecCtl(`spawn bad net=bridge cmd=/bin/sh`); !errors.Is(err, universe.ErrInvalidCommand) {
		t.Fatalf("expected ErrInvalidCommand for net=bridge, got %v", err)
	}
}

func TestExecCtlUpperDir(t *testing.T) {
	spawner := newFakeSpawner()
	root, err := universe.NewRoot("root", spawner)
	if err != nil {
		t.Fatalf("NewRoot failed: %v", err)
	}

	if _, err := root.ExecCtl(`spawn proj pkg=alpine upper=/tmp/demo-app cmd=/bin/sh`); err != nil {
		t.Fatalf("ExecCtl upper= failed: %v", err)
	}
	proj, ok := root.Child("proj")
	if !ok {
		t.Fatalf("expected child 'proj' to exist")
	}
	if proj.UpperDir() != "/tmp/demo-app" {
		t.Fatalf("proj.UpperDir() = %q, want /tmp/demo-app", proj.UpperDir())
	}
	if !strings.Contains(proj.Status(), "upper=/tmp/demo-app\n") {
		t.Fatalf("proj.Status() missing upper=/tmp/demo-app:\n%s", proj.Status())
	}

	for _, bad := range []string{
		`spawn rel upper=rel/path cmd=/bin/sh`,
		`spawn unclean upper=/tmp/demo/../etc cmd=/bin/sh`,
	} {
		if _, err := root.ExecCtl(bad); !errors.Is(err, universe.ErrInvalidCommand) {
			t.Fatalf("expected ErrInvalidCommand for %q, got %v", bad, err)
		}
	}
}
