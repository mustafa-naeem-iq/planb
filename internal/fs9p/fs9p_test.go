package fs9p_test

import (
	"bytes"
	"io"
	"net"
	"strings"
	"testing"
	"time"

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

type consoleSpawner struct {
	cons universe.Console
}

type consoleProc struct{ cons universe.Console }

func (p *consoleProc) PID() int                  { return 42 }
func (p *consoleProc) Kill() error               { return p.cons.Close() }
func (p *consoleProc) Console() universe.Console { return p.cons }

func (s *consoleSpawner) Spawn(_ universe.Spec) (universe.Process, error) {
	return &consoleProc{cons: s.cons}, nil
}

type rwPair struct {
	r io.ReadCloser
	w io.WriteCloser
}

func (p *rwPair) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p *rwPair) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p *rwPair) Close() error {
	_ = p.r.Close()
	return p.w.Close()
}

func TestNinePConsoleStreaming(t *testing.T) {
	outR, outW := io.Pipe()
	inR, inW := io.Pipe()
	cs := universe.NewConsoleStream(&rwPair{r: outR, w: inW}, nil)
	defer cs.Close()

	root, err := universe.NewRoot("root", &consoleSpawner{cons: cs})
	if err != nil {
		t.Fatalf("NewRoot: %v", err)
	}
	if _, err := root.SpawnChild(universe.Spec{Name: "app", Command: []string{"/bin/sh"}}); err != nil {
		t.Fatalf("SpawnChild: %v", err)
	}

	srv := fs9p.NewServer(root)

	// Connection 1: blocking reader on /universes/app/cons
	s1, c1 := net.Pipe()
	defer s1.Close()
	defer c1.Close()
	go srv.ServeConn(s1)

	readCli, err := fs9p.NewClient(c1)
	if err != nil {
		t.Fatalf("NewClient readCli: %v", err)
	}
	defer readCli.Close()

	// Connection 2: writer on /universes/app/cons + control calls
	s2, c2 := net.Pipe()
	defer s2.Close()
	defer c2.Close()
	go srv.ServeConn(s2)

	writeCli, err := fs9p.NewClient(c2)
	if err != nil {
		t.Fatalf("NewClient writeCli: %v", err)
	}
	defer writeCli.Close()

	streamR, err := readCli.OpenStream("/universes/app/cons", fs9p.OREAD)
	if err != nil {
		t.Fatalf("OpenStream OREAD: %v", err)
	}
	defer streamR.Close()

	streamW, err := writeCli.OpenStream("/universes/app/cons", fs9p.OWRITE)
	if err != nil {
		t.Fatalf("OpenStream OWRITE: %v", err)
	}
	defer streamW.Close()

	// Verify /cons appears in directory listing
	entries, err := writeCli.List("/universes/app")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	foundCons := false
	for _, e := range entries {
		if e.Name == "cons" {
			foundCons = true
		}
	}
	if !foundCons {
		t.Fatalf("expected 'cons' in /universes/app listing")
	}

	// Start concurrent reader draining /universes/app/cons
	gotOut := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, streamR)
		gotOut <- buf.String()
	}()

	// Write input via 9P /cons -> child reads from inR
	gotIn := make(chan string, 1)
	go func() {
		b := make([]byte, 32)
		n, _ := inR.Read(b)
		gotIn <- string(b[:n])
	}()

	if _, err := streamW.Write([]byte("hostname\n")); err != nil {
		t.Fatalf("streamW.Write: %v", err)
	}
	if in := <-gotIn; in != "hostname\n" {
		t.Fatalf("child received %q, want hostname\\n", in)
	}

	// Child writes output and exits -> 9P reader gets full output + EOF
	time.Sleep(15 * time.Millisecond)
	_, _ = outW.Write([]byte("app\n"))
	_ = outW.Close()

	select {
	case out := <-gotOut:
		if out != "app\n" {
			t.Fatalf("9P console read %q, want app\\n", out)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for 9P /cons EOF")
	}
	_ = inR.Close()
}
