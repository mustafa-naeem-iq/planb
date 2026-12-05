package universe_test

import (
	"bytes"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/mustafa-naeem-iq/planb/internal/universe"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type pipeBackend struct {
	r io.ReadCloser
	w io.WriteCloser
}

func (b *pipeBackend) Read(p []byte) (int, error)  { return b.r.Read(p) }
func (b *pipeBackend) Write(p []byte) (int, error) { return b.w.Write(p) }
func (b *pipeBackend) Close() error {
	_ = b.r.Close()
	return b.w.Close()
}

func TestConsoleStreamReadWriteDrainAndFallback(t *testing.T) {
	// Side A (child PTY slave): writes output to outW, reads input from inR.
	// Side B (ConsoleStream): reads from outR, writes to inW.
	outR, outW := io.Pipe()
	inR, inW := io.Pipe()
	backend := &pipeBackend{r: outR, w: inW}

	var fallback syncBuffer
	cs := universe.NewConsoleStream(backend, &fallback)
	defer cs.Close()

	// 1. Before any reader attaches, output mirrors to FallbackWriter AND stays buffered for /cons.
	_, _ = outW.Write([]byte("bootlog\n"))
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if fallback.Len() > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if fallback.String() != "bootlog\n" {
		t.Fatalf("fallback = %q, want %q", fallback.String(), "bootlog\n")
	}

	// 2. Write from console caller -> child receives it on inR.
	doneIn := make(chan string, 1)
	go func() {
		buf := make([]byte, 32)
		n, _ := inR.Read(buf)
		doneIn <- string(buf[:n])
	}()
	if _, err := cs.Write([]byte("ls\n")); err != nil {
		t.Fatalf("cs.Write: %v", err)
	}
	if got := <-doneIn; got != "ls\n" {
		t.Fatalf("child read %q, want %q", got, "ls\n")
	}

	// 3. Attach reader via Read, write fast output and immediately close child writer:
	// ConsoleStream must deliver all bytes before returning io.EOF!
	firstChunk := make(chan string, 1)
	go func() {
		var all []byte
		buf := make([]byte, 64)
		for {
			n, err := cs.Read(buf)
			if n > 0 {
				all = append(all, buf[:n]...)
			}
			if err != nil {
				firstChunk <- string(all)
				return
			}
		}
	}()

	// Give reader a moment to attach
	time.Sleep(20 * time.Millisecond)
	_, _ = outW.Write([]byte("hello "))
	_, _ = outW.Write([]byte("universe\n"))
	_ = outW.Close()

	gotAll := <-firstChunk
	if gotAll != "bootlog\nhello universe\n" {
		t.Fatalf("attached Read got %q, want %q", gotAll, "bootlog\nhello universe\n")
	}
	_ = inR.Close()
}

func TestConsoleStreamFastExitBeforeAttach(t *testing.T) {
	outR, outW := io.Pipe()
	inR, inW := io.Pipe()
	backend := &pipeBackend{r: outR, w: inW}

	var fallback syncBuffer
	cs := universe.NewConsoleStream(backend, &fallback)
	defer cs.Close()

	_, _ = outW.Write([]byte("fast output\n"))
	_ = outW.Close()

	// Wait briefly so pump hits EOF (backendDone) before any Read attaches.
	time.Sleep(25 * time.Millisecond)

	drained := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		cs.WaitDrained(500 * time.Millisecond)
		drained <- time.Since(start)
	}()

	time.Sleep(15 * time.Millisecond)

	var all []byte
	buf := make([]byte, 64)
	for {
		n, err := cs.Read(buf)
		if n > 0 {
			all = append(all, buf[:n]...)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("cs.Read unexpected error: %v", err)
		}
	}
	if string(all) != "fast output\n" {
		t.Fatalf("Read after fast exit got %q, want %q", string(all), "fast output\n")
	}
	if d := <-drained; d >= 400*time.Millisecond {
		t.Fatalf("WaitDrained took %v after drain, expected prompt wakeup", d)
	}
	_ = inR.Close()
}
