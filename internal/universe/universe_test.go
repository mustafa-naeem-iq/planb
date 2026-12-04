package universe_test

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"planb/internal/budget"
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
	failOn  string
}

func newFakeSpawner() *fakeSpawner {
	return &fakeSpawner{
		nextPID: 100,
		spawned: make(map[string]*fakeProc),
	}
}

func (s *fakeSpawner) Spawn(spec universe.Spec) (universe.Process, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failOn != "" && spec.Name == s.failOn {
		return nil, errors.New("simulated spawn failure")
	}
	s.nextPID++
	p := &fakeProc{pid: s.nextPID}
	s.spawned[spec.CgroupPath] = p
	return p, nil
}

func TestRecursiveUniverseNestingAndBudgetReclamation(t *testing.T) {
	spawner := newFakeSpawner()

	// Root universe: 2G RAM, 100% CPU
	root, err := universe.NewRoot("root", budget.Budget{
		MemoryBytes: 2 * budget.GiB,
		CPUMilli:    1000,
	}, spawner)
	if err != nil {
		t.Fatalf("NewRoot failed: %v", err)
	}

	// Level 1: rails universe carved from root (1G RAM, 50% CPU)
	rails, err := root.SpawnChild(universe.Spec{
		Name:    "rails",
		Command: []string{"/usr/bin/ruby", "server.rb"},
		Budget:  budget.Budget{MemoryBytes: 1 * budget.GiB, CPUMilli: 500},
	})
	if err != nil {
		t.Fatalf("SpawnChild rails failed: %v", err)
	}
	if rails.Path() != "root/rails" {
		t.Fatalf("rails.Path() = %q, want root/rails", rails.Path())
	}

	// Level 2: python universe carved from rails (256M RAM, 20% CPU)
	py, err := rails.SpawnChild(universe.Spec{
		Name:    "python",
		Command: []string{"/usr/bin/python3", "worker.py"},
		Budget:  budget.Budget{MemoryBytes: 256 * budget.MiB, CPUMilli: 200},
	})
	if err != nil {
		t.Fatalf("SpawnChild python failed: %v", err)
	}
	if py.Path() != "root/rails/python" {
		t.Fatalf("py.Path() = %q, want root/rails/python", py.Path())
	}

	// Level 3: grandchild universe cannot exceed python's remaining budget
	_, err = py.SpawnChild(universe.Spec{
		Name:   "overflow",
		Budget: budget.Budget{MemoryBytes: 512 * budget.MiB, CPUMilli: 100},
	})
	if !errors.Is(err, budget.ErrInsufficientMemory) {
		t.Fatalf("expected ErrInsufficientMemory for grandchild overflow, got %v", err)
	}

	// Verify rails remaining budget: 768M RAM, 30% CPU
	railsAvail := rails.Available()
	if railsAvail.MemoryBytes != 768*budget.MiB || railsAvail.CPUMilli != 300 {
		t.Fatalf("rails available = %+v, want 768M / 300m", railsAvail)
	}

	// Kill rails -> must cascade kill python and reclaim rails budget to root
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
	if got := root.Available(); got != root.Budget() {
		t.Fatalf("expected full budget reclaimed to root, got %+v != %+v", got, root.Budget())
	}
}

func TestSpawnFailureReleasesBudget(t *testing.T) {
	spawner := newFakeSpawner()
	spawner.failOn = "broken"

	root, err := universe.NewRoot("root", budget.Budget{MemoryBytes: 1 * budget.GiB, CPUMilli: 1000}, spawner)
	if err != nil {
		t.Fatalf("NewRoot failed: %v", err)
	}

	_, err = root.SpawnChild(universe.Spec{
		Name:    "broken",
		Command: []string{"/bin/false"},
		Budget:  budget.Budget{MemoryBytes: 512 * budget.MiB, CPUMilli: 500},
	})
	if err == nil {
		t.Fatalf("expected spawn error")
	}
	if got := root.Available(); got != root.Budget() {
		t.Fatalf("budget leaked on spawn failure: available=%+v, total=%+v", got, root.Budget())
	}
}

func TestExecCtlProtocol(t *testing.T) {
	spawner := newFakeSpawner()
	root, err := universe.NewRoot("root", budget.Budget{MemoryBytes: 2 * budget.GiB, CPUMilli: 1000}, spawner)
	if err != nil {
		t.Fatalf("NewRoot failed: %v", err)
	}

	// Spawn via Plan 9 ctl string
	if _, err := root.ExecCtl("spawn nano mem=256M cpu=20% cmd=/usr/bin/nano notes.txt"); err != nil {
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
	if _, err := nanoUni.ExecCtl("spawn nano2 mem=128M cpu=10% cmd=/usr/bin/nano inner.txt"); err != nil {
		t.Fatalf("ExecCtl nested spawn failed: %v", err)
	}
	if _, ok := nanoUni.Child("nano2"); !ok {
		t.Fatalf("expected nested child 'nano2' inside 'nano'")
	}

	// Resize nano up within root's headroom
	if _, err := nanoUni.ExecCtl("limit mem=512M cpu=25%"); err != nil {
		t.Fatalf("ExecCtl limit failed: %v", err)
	}
	if nanoUni.Budget().MemoryBytes != 512*budget.MiB || nanoUni.Budget().CPUMilli != 250 {
		t.Fatalf("unexpected resized budget: %+v", nanoUni.Budget())
	}

	// Kill nano via ctl -> reclaims everything back to root
	if _, err := nanoUni.ExecCtl("kill"); err != nil {
		t.Fatalf("ExecCtl kill failed: %v", err)
	}
	if _, ok := root.Child("nano"); ok {
		t.Fatalf("expected nano removed after ctl kill")
	}
}
