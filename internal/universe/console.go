package universe

import (
	"io"
	"sync"
	"time"
)

const maxConsoleBufferBytes = 1024 * 1024

// Console represents a bidirectional byte stream (e.g., PTY master) attached to a Universe.
type Console interface {
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	Close() error
}

// ConsoleStream bridges an OS console backend (such as a Linux PTY master) to 9P2000 /cons
// readers/writers, draining all buffered output before returning io.EOF after backend closure.
type ConsoleStream struct {
	backend     io.ReadWriteCloser
	fallback    io.Writer
	mu          sync.Mutex
	cond        *sync.Cond
	buf         []byte
	attached    bool
	backendDone bool
	closed      bool
}

func NewConsoleStream(backend io.ReadWriteCloser, fallback io.Writer) *ConsoleStream {
	cs := &ConsoleStream{
		backend:  backend,
		fallback: fallback,
	}
	cs.cond = sync.NewCond(&cs.mu)
	if backend != nil {
		go cs.pump()
	} else {
		cs.backendDone = true
	}
	return cs
}

func (s *ConsoleStream) pump() {
	tmp := make([]byte, 4096)
	for {
		n, err := s.backend.Read(tmp)
		if n > 0 {
			var fb io.Writer
			var chunk []byte

			s.mu.Lock()
			if !s.attached && s.fallback != nil {
				fb = s.fallback
				chunk = append([]byte(nil), tmp[:n]...)
			}
			if len(s.buf)+n > maxConsoleBufferBytes {
				drop := (len(s.buf) + n) - maxConsoleBufferBytes
				if drop >= len(s.buf) {
					s.buf = nil
				} else {
					s.buf = append([]byte(nil), s.buf[drop:]...)
				}
			}
			s.buf = append(s.buf, tmp[:n]...)
			s.cond.Broadcast()
			s.mu.Unlock()

			if fb != nil {
				_, _ = fb.Write(chunk)
			}
		}
		if err != nil {
			s.mu.Lock()
			s.backendDone = true
			s.cond.Broadcast()
			s.mu.Unlock()
			return
		}
	}
}

func (s *ConsoleStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	s.attached = true
	for len(s.buf) == 0 && !s.backendDone && !s.closed {
		s.cond.Wait()
	}
	if len(s.buf) > 0 {
		n := copy(p, s.buf)
		if n == len(s.buf) {
			s.buf = s.buf[:0]
			s.cond.Broadcast()
		} else {
			copy(s.buf, s.buf[n:])
			s.buf = s.buf[:len(s.buf)-n]
		}
		return n, nil
	}
	return 0, io.EOF
}

func (s *ConsoleStream) Write(p []byte) (int, error) {
	if s.backend == nil {
		return 0, io.ErrClosedPipe
	}
	return s.backend.Write(p)
}

func (s *ConsoleStream) Done() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.backendDone || s.closed
}

func (s *ConsoleStream) Close() error {
	s.mu.Lock()
	s.closed = true
	s.cond.Broadcast()
	s.mu.Unlock()
	if s.backend != nil {
		return s.backend.Close()
	}
	return nil
}

// WaitDrained waits up to timeout for the backend to finish and all buffered output to be read.
func (s *ConsoleStream) WaitDrained(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.mu.Lock()
		defer s.mu.Unlock()
		for !(s.backendDone && len(s.buf) == 0) && !s.closed {
			if time.Now().After(deadline) {
				return
			}
			s.cond.Wait()
		}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		s.mu.Lock()
		s.cond.Broadcast()
		s.mu.Unlock()
	}
}
