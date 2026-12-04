package fs9p

import (
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
)

// Client is a synchronous 9P2000 client for talking to a PlanB Universe tree.
type Client struct {
	mu      sync.Mutex
	conn    net.Conn
	msize   uint32
	nextTag uint16
	nextFid uint32
	rootFid uint32
}

func NewClient(conn net.Conn) (*Client, error) {
	c := &Client{
		conn:    conn,
		msize:   DefaultMsize,
		nextTag: 1,
		nextFid: 1,
		rootFid: 0,
	}

	// 1. Tversion
	var ve enc
	ve.u32(c.msize)
	ve.str(ProtocolVersion)
	fr, err := c.rpc(Tversion, NoTag, ve.buf)
	if err != nil {
		return nil, err
	}
	if fr.msgType != Rversion {
		return nil, fmt.Errorf("%w: expected Rversion, got %d", ErrProtocol, fr.msgType)
	}
	vd := dec{b: fr.payload}
	c.msize = vd.u32()
	ver := vd.str()
	if vd.err != nil || ver != ProtocolVersion {
		return nil, fmt.Errorf("%w: unsupported server version %q", ErrProtocol, ver)
	}

	// 2. Tattach
	var ae enc
	ae.u32(c.rootFid)
	ae.u32(NoFid)
	ae.str("planb")
	ae.str("")
	fr, err = c.rpc(Tattach, c.allocTag(), ae.buf)
	if err != nil {
		return nil, err
	}
	if fr.msgType != Rattach {
		return nil, fmt.Errorf("%w: expected Rattach, got %d", ErrProtocol, fr.msgType)
	}

	return c, nil
}

func (c *Client) Close() error {
	return c.conn.Close()
}

func (c *Client) allocTag() uint16 {
	t := c.nextTag
	c.nextTag++
	if c.nextTag == NoTag || c.nextTag == 0 {
		c.nextTag = 1
	}
	return t
}

func (c *Client) allocFid() uint32 {
	f := c.nextFid
	c.nextFid++
	return f
}

func (c *Client) rpc(msgType uint8, tag uint16, payload []byte) (frame, error) {
	if err := writeFrame(c.conn, msgType, tag, payload); err != nil {
		return frame{}, err
	}
	fr, err := readFrame(c.conn, c.msize)
	if err != nil {
		return frame{}, err
	}
	if fr.msgType == Rerror {
		d := dec{b: fr.payload}
		msg := d.str()
		return frame{}, errors.New(msg)
	}
	return fr, nil
}

func splitPath(p string) []string {
	clean := strings.Trim(p, "/")
	if clean == "" {
		return nil
	}
	return strings.Split(clean, "/")
}

func (c *Client) walk(path string) (uint32, error) {
	elems := splitPath(path)
	newFid := c.allocFid()
	var e enc
	e.u32(c.rootFid)
	e.u32(newFid)
	e.u16(uint16(len(elems)))
	for _, el := range elems {
		e.str(el)
	}
	fr, err := c.rpc(Twalk, c.allocTag(), e.buf)
	if err != nil {
		return 0, err
	}
	if fr.msgType != Rwalk {
		return 0, fmt.Errorf("%w: expected Rwalk, got %d", ErrProtocol, fr.msgType)
	}
	d := dec{b: fr.payload}
	nwqid := int(d.u16())
	if d.err != nil {
		return 0, d.err
	}
	if nwqid != len(elems) {
		return 0, fmt.Errorf("path not found: %s", path)
	}
	return newFid, nil
}

func (c *Client) clunk(fid uint32) {
	var e enc
	e.u32(fid)
	_, _ = c.rpc(Tclunk, c.allocTag(), e.buf)
}

func (c *Client) open(fid uint32, mode uint8) (uint32, error) {
	var e enc
	e.u32(fid)
	e.u8(mode)
	fr, err := c.rpc(Topen, c.allocTag(), e.buf)
	if err != nil {
		return 0, err
	}
	if fr.msgType != Ropen {
		return 0, fmt.Errorf("%w: expected Ropen, got %d", ErrProtocol, fr.msgType)
	}
	d := dec{b: fr.payload}
	_ = d.qid()
	iounit := d.u32()
	if iounit == 0 {
		iounit = c.msize - 24
	}
	return iounit, d.err
}

func (c *Client) readAll(fid uint32, iounit uint32) ([]byte, error) {
	var out []byte
	var offset uint64
	for {
		var e enc
		e.u32(fid)
		e.u64(offset)
		e.u32(iounit)
		fr, err := c.rpc(Tread, c.allocTag(), e.buf)
		if err != nil {
			return nil, err
		}
		if fr.msgType != Rread {
			return nil, fmt.Errorf("%w: expected Rread, got %d", ErrProtocol, fr.msgType)
		}
		d := dec{b: fr.payload}
		n := d.u32()
		if d.err != nil || uint32(len(d.b)) < n {
			return nil, ErrProtocol
		}
		if n == 0 {
			break
		}
		out = append(out, d.b[:n]...)
		offset += uint64(n)
	}
	return out, nil
}

// ReadFile reads the entire virtual file at path over 9P2000.
func (c *Client) ReadFile(path string) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	fid, err := c.walk(path)
	if err != nil {
		return nil, err
	}
	defer c.clunk(fid)

	iounit, err := c.open(fid, OREAD)
	if err != nil {
		return nil, err
	}
	return c.readAll(fid, iounit)
}

// WriteFile writes data to path over 9P2000 (e.g. /ctl or /limits/memory).
func (c *Client) WriteFile(path string, data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	fid, err := c.walk(path)
	if err != nil {
		return err
	}
	defer c.clunk(fid)

	if _, err := c.open(fid, OWRITE); err != nil {
		return err
	}
	var e enc
	e.u32(fid)
	e.u64(0)
	e.u32(uint32(len(data)))
	e.buf = append(e.buf, data...)
	fr, err := c.rpc(Twrite, c.allocTag(), e.buf)
	if err != nil {
		return err
	}
	if fr.msgType != Rwrite {
		return fmt.Errorf("%w: expected Rwrite, got %d", ErrProtocol, fr.msgType)
	}
	return nil
}

// Truncate issues a 9P2000 Twstat setting length=0 (matching Linux v9fs O_TRUNC behavior).
func (c *Client) Truncate(path string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	fid, err := c.walk(path)
	if err != nil {
		return err
	}
	defer c.clunk(fid)

	st := encodeStat(Stat{
		Type:   0xFFFF,
		Dev:    0xFFFFFFFF,
		Qid:    Qid{Type: 0xFF, Vers: 0xFFFFFFFF, Path: 0xFFFFFFFFFFFFFFFF},
		Mode:   0xFFFFFFFF,
		Atime:  0xFFFFFFFF,
		Mtime:  0xFFFFFFFF,
		Length: 0,
	})
	var e enc
	e.u32(fid)
	e.buf = append(e.buf, st...)
	fr, err := c.rpc(Twstat, c.allocTag(), e.buf)
	if err != nil {
		return err
	}
	if fr.msgType != Rwstat {
		return fmt.Errorf("%w: expected Rwstat, got %d", ErrProtocol, fr.msgType)
	}
	return nil
}

// List reads and decodes 9P2000 Stat entries for a directory path.
func (c *Client) List(path string) ([]Stat, error) {
	raw, err := c.ReadFile(path)
	if err != nil {
		return nil, err
	}
	d := dec{b: raw}
	var stats []Stat
	for len(d.b) > 0 {
		st := decodeStat(&d)
		if d.err != nil {
			return nil, d.err
		}
		stats = append(stats, st)
	}
	return stats, nil
}

type fileStream struct {
	client *Client
	fid    uint32
	iounit uint32
}

// OpenStream opens a 9P2000 file for streaming reads or writes (e.g. /cons).
func (c *Client) OpenStream(path string, mode uint8) (io.ReadWriteCloser, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	fid, err := c.walk(path)
	if err != nil {
		return nil, err
	}
	iounit, err := c.open(fid, mode)
	if err != nil {
		c.clunk(fid)
		return nil, err
	}
	return &fileStream{
		client: c,
		fid:    fid,
		iounit: iounit,
	}, nil
}

func (s *fileStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	count := uint32(len(p))
	if count > s.iounit {
		count = s.iounit
	}

	s.client.mu.Lock()
	defer s.client.mu.Unlock()

	var e enc
	e.u32(s.fid)
	e.u64(0)
	e.u32(count)
	fr, err := s.client.rpc(Tread, s.client.allocTag(), e.buf)
	if err != nil {
		return 0, err
	}
	if fr.msgType != Rread {
		return 0, fmt.Errorf("%w: expected Rread, got %d", ErrProtocol, fr.msgType)
	}
	d := dec{b: fr.payload}
	n := d.u32()
	if d.err != nil || uint32(len(d.b)) < n {
		return 0, ErrProtocol
	}
	if n == 0 {
		return 0, io.EOF
	}
	copy(p, d.b[:n])
	return int(n), nil
}

func (s *fileStream) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	written := 0
	for len(p) > 0 {
		chunk := p
		if uint32(len(chunk)) > s.iounit {
			chunk = p[:s.iounit]
		}
		s.client.mu.Lock()
		var e enc
		e.u32(s.fid)
		e.u64(0)
		e.u32(uint32(len(chunk)))
		e.buf = append(e.buf, chunk...)
		fr, err := s.client.rpc(Twrite, s.client.allocTag(), e.buf)
		s.client.mu.Unlock()
		if err != nil {
			return written, err
		}
		if fr.msgType != Rwrite {
			return written, fmt.Errorf("%w: expected Rwrite, got %d", ErrProtocol, fr.msgType)
		}
		written += len(chunk)
		p = p[len(chunk):]
	}
	return written, nil
}

func (s *fileStream) Close() error {
	s.client.mu.Lock()
	defer s.client.mu.Unlock()
	s.client.clunk(s.fid)
	return nil
}
