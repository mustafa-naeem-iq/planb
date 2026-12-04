package fs9p_test

import (
	"net"
	"strings"
	"testing"

	"planb/internal/fs9p"
	"planb/internal/universe"
)

type fakeUsageSpawner struct {
	usages map[string]universe.Usage
}

func (f *fakeUsageSpawner) Spawn(_ universe.Spec) (universe.Process, error) {
	return nil, nil
}

func (f *fakeUsageSpawner) Usage(cgroupPath string) (universe.Usage, error) {
	return f.usages[cgroupPath], nil
}

func TestNinePRecursiveUniverseControlTree(t *testing.T) {
	spawner := &fakeUsageSpawner{
		usages: map[string]universe.Usage{
			"root/rails":        {MemoryBytes: 30 * 1024 * 1024, CPUUsec: 9000},
			"root/rails/python": {MemoryBytes: 20 * 1024 * 1024, CPUUsec: 4000},
		},
	}

	root, err := universe.NewRoot("root", spawner)
	if err != nil {
		t.Fatalf("NewRoot failed: %v", err)
	}
	if err := root.RegisterService("9p", "unix:///tmp/planb.sock"); err != nil {
		t.Fatalf("RegisterService failed: %v", err)
	}

	srvConn, cliConn := net.Pipe()
	defer srvConn.Close()
	defer cliConn.Close()

	srv := fs9p.NewServer(root)
	go srv.ServeConn(srvConn)

	client, err := fs9p.NewClient(cliConn)
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	defer client.Close()

	// 1. List root directory
	entries, err := client.List("/")
	if err != nil {
		t.Fatalf("List(/) failed: %v", err)
	}
	gotNames := make(map[string]bool)
	for _, e := range entries {
		gotNames[e.Name] = true
	}
	for _, want := range []string{"ctl", "status", "usage", "universes", "srv"} {
		if !gotNames[want] {
			t.Fatalf("missing root entry %q in %+v", want, entries)
		}
	}

	// 2. Read /srv/9p
	srvData, err := client.ReadFile("/srv/9p")
	if err != nil {
		t.Fatalf("ReadFile(/srv/9p) failed: %v", err)
	}
	if strings.TrimSpace(string(srvData)) != "unix:///tmp/planb.sock" {
		t.Fatalf("unexpected /srv/9p content: %q", string(srvData))
	}

	// 3. Spawn rails inside root over 9P2000 /ctl (no static mem=/cpu= caps)
	if err := client.WriteFile("/ctl", []byte("spawn rails cmd=/usr/bin/ruby server.rb\n")); err != nil {
		t.Fatalf("WriteFile(/ctl) spawn rails failed: %v", err)
	}

	// 4. Spawn python INSIDE rails over 9P2000 /universes/rails/ctl (recursive!)
	if err := client.WriteFile("/universes/rails/ctl", []byte("spawn python cmd=/usr/bin/python3 app.py\n")); err != nil {
		t.Fatalf("WriteFile(/universes/rails/ctl) spawn python failed: %v", err)
	}

	// 5. Inspect deeply nested python status over 9P2000
	pyStatus, err := client.ReadFile("/universes/rails/universes/python/status")
	if err != nil {
		t.Fatalf("ReadFile(python/status) failed: %v", err)
	}
	if !strings.Contains(string(pyStatus), "path=root/rails/python") || !strings.Contains(string(pyStatus), "state=running") {
		t.Fatalf("unexpected python status:\n%s", string(pyStatus))
	}

	// 6. Inspect dynamic usage over 9P2000
	railsUsage, err := client.ReadFile("/universes/rails/usage")
	if err != nil {
		t.Fatalf("ReadFile(rails/usage) failed: %v", err)
	}
	if !strings.Contains(string(railsUsage), "mem=30M\n") || !strings.Contains(string(railsUsage), "cpu_usec=9000\n") {
		t.Fatalf("unexpected rails usage:\n%s", string(railsUsage))
	}

	// 7. Kill rails over 9P2000 -> cascades to python & cleans /universes
	if err := client.WriteFile("/universes/rails/ctl", []byte("kill\n")); err != nil {
		t.Fatalf("WriteFile(rails/ctl kill) failed: %v", err)
	}
	children, err := client.List("/universes")
	if err != nil {
		t.Fatalf("List(/universes) failed: %v", err)
	}
	if len(children) != 0 {
		t.Fatalf("expected 0 universes after kill, got %d", len(children))
	}
}

func TestNinePTwstatForShellRedirection(t *testing.T) {
	root, err := universe.NewRoot("root", nil)
	if err != nil {
		t.Fatalf("NewRoot failed: %v", err)
	}

	srvConn, cliConn := net.Pipe()
	defer srvConn.Close()
	defer cliConn.Close()

	srv := fs9p.NewServer(root)
	go srv.ServeConn(srvConn)

	client, err := fs9p.NewClient(cliConn)
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	defer client.Close()

	// Writable control files must accept Twstat truncate (issued by Linux v9fs on O_TRUNC / >).
	if err := client.Truncate("/ctl"); err != nil {
		t.Fatalf("Truncate(/ctl) failed: %v", err)
	}

	// Read-only files must reject Twstat truncate with Rerror.
	if err := client.Truncate("/status"); err == nil {
		t.Fatalf("expected Truncate(/status) on read-only file to fail")
	}
	if err := client.Truncate("/usage"); err == nil {
		t.Fatalf("expected Truncate(/usage) on read-only file to fail")
	}
}
