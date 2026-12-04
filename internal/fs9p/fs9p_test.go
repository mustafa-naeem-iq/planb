package fs9p_test

import (
	"net"
	"strings"
	"testing"

	"planb/internal/box"
	"planb/internal/budget"
	"planb/internal/fs9p"
)

func TestNinePRecursiveBoxControlTree(t *testing.T) {
	root, err := box.NewRoot("root", budget.Budget{
		MemoryBytes: 2 * budget.GiB,
		CPUMilli:    1000,
	}, nil)
	if err != nil {
		t.Fatalf("NewRoot failed: %v", err)
	}
	if err := root.RegisterService("boxd", "unix:///tmp/planb.sock"); err != nil {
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
	for _, want := range []string{"ctl", "status", "limits", "children", "srv"} {
		if !gotNames[want] {
			t.Fatalf("missing root entry %q in %+v", want, entries)
		}
	}

	// 2. Read /srv/boxd
	srvData, err := client.ReadFile("/srv/boxd")
	if err != nil {
		t.Fatalf("ReadFile(/srv/boxd) failed: %v", err)
	}
	if strings.TrimSpace(string(srvData)) != "unix:///tmp/planb.sock" {
		t.Fatalf("unexpected /srv/boxd content: %q", string(srvData))
	}

	// 3. Spawn rails inside root over 9P2000 /ctl
	if err := client.WriteFile("/ctl", []byte("spawn rails mem=1G cpu=50% cmd=/usr/bin/ruby server.rb\n")); err != nil {
		t.Fatalf("WriteFile(/ctl) spawn rails failed: %v", err)
	}

	// 4. Spawn python INSIDE rails over 9P2000 /children/rails/ctl (recursive!)
	if err := client.WriteFile("/children/rails/ctl", []byte("spawn python mem=256M cpu=20% cmd=/usr/bin/python3 app.py\n")); err != nil {
		t.Fatalf("WriteFile(/children/rails/ctl) spawn python failed: %v", err)
	}

	// 5. Inspect deeply nested python status over 9P2000
	pyStatus, err := client.ReadFile("/children/rails/children/python/status")
	if err != nil {
		t.Fatalf("ReadFile(python/status) failed: %v", err)
	}
	if !strings.Contains(string(pyStatus), "path=root/rails/python") || !strings.Contains(string(pyStatus), "mem=256M") {
		t.Fatalf("unexpected python status:\n%s", string(pyStatus))
	}

	// 6. Inspect rails available limits
	avail, err := client.ReadFile("/children/rails/limits/available")
	if err != nil {
		t.Fatalf("ReadFile(rails/limits/available) failed: %v", err)
	}
	if !strings.Contains(string(avail), "mem=768M") || !strings.Contains(string(avail), "cpu=30%") {
		t.Fatalf("unexpected rails available:\n%s", string(avail))
	}

	// 7. Resize rails memory via direct file write to /children/rails/limits/memory
	if err := client.WriteFile("/children/rails/limits/memory", []byte("1536M\n")); err != nil {
		t.Fatalf("WriteFile(rails/limits/memory) failed: %v", err)
	}
	memData, err := client.ReadFile("/children/rails/limits/memory")
	if err != nil {
		t.Fatalf("ReadFile(rails/limits/memory) failed: %v", err)
	}
	if strings.TrimSpace(string(memData)) != "1536M" {
		t.Fatalf("expected 1536M after write, got %q", string(memData))
	}

	// 8. Attempting to over-allocate beyond root's 2G must return a 9P Rerror
	if err := client.WriteFile("/children/rails/limits/memory", []byte("4G\n")); err == nil {
		t.Fatalf("expected 9P error when exceeding root memory budget")
	}

	// 9. Kill rails over 9P2000 -> cascades to python & cleans /children
	if err := client.WriteFile("/children/rails/ctl", []byte("kill\n")); err != nil {
		t.Fatalf("WriteFile(rails/ctl kill) failed: %v", err)
	}
	children, err := client.List("/children")
	if err != nil {
		t.Fatalf("List(/children) failed: %v", err)
	}
	if len(children) != 0 {
		t.Fatalf("expected 0 children after kill, got %d", len(children))
	}
}
