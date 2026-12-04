package fs9p

import (
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
	"time"

	"planb/internal/alloc"
	"planb/internal/universe"
)

type nodeKind int

const (
	kindUniverseDir nodeKind = iota
	kindCtlFile
	kindStatusFile
	kindLimitsDir
	kindLimitMemFile
	kindLimitCPUFile
	kindLimitAvailFile
	kindUniversesDir
	kindSrvDir
	kindSrvFile
)

type vnode struct {
	kind     nodeKind
	universe *universe.Universe
	svcName  string
	name     string
	parent   *vnode
}

func (n *vnode) isWritable() bool {
	switch n.kind {
	case kindCtlFile, kindLimitMemFile, kindLimitCPUFile:
		return true
	default:
		return false
	}
}

func (n *vnode) isDir() bool {
	switch n.kind {
	case kindUniverseDir, kindLimitsDir, kindUniversesDir, kindSrvDir:
		return true
	default:
		return false
	}
}

func (n *vnode) qid() Qid {
	qt := uint8(QTFILE)
	if n.isDir() {
		qt = QTDIR
	}
	key := fmt.Sprintf("%s:%d:%s:%s", n.universe.Path(), n.kind, n.name, n.svcName)
	return Qid{Type: qt, Vers: 0, Path: qidPath(key)}
}

func (n *vnode) readBytes() []byte {
	switch n.kind {
	case kindCtlFile:
		return []byte("commands: spawn <name> mem=<size> cpu=<quota> [pkg=<name>] [rootfs=<path>] [cmd=<...>] | limit [mem=<size>] [cpu=<quota>] | kill\n")
	case kindStatusFile:
		return []byte(n.universe.Status())
	case kindLimitMemFile:
		return []byte(alloc.FormatMemory(n.universe.Resources().MemoryBytes) + "\n")
	case kindLimitCPUFile:
		return []byte(alloc.FormatCPU(n.universe.Resources().CPUMilli) + "\n")
	case kindLimitAvailFile:
		a := n.universe.Available()
		return []byte(fmt.Sprintf("mem=%s\ncpu=%s\n", alloc.FormatMemory(a.MemoryBytes), alloc.FormatCPU(a.CPUMilli)))
	case kindSrvFile:
		svcs := n.universe.Services()
		return []byte(svcs[n.svcName] + "\n")
	default:
		return nil
	}
}

func (n *vnode) writeBytes(data []byte) error {
	text := strings.TrimSpace(string(data))
	switch n.kind {
	case kindCtlFile:
		_, err := n.universe.ExecCtl(text)
		return err
	case kindLimitMemFile:
		mem, err := alloc.ParseMemory(text)
		if err != nil {
			return err
		}
		cur := n.universe.Resources()
		cur.MemoryBytes = mem
		return n.universe.UpdateResources(cur)
	case kindLimitCPUFile:
		cpu, err := alloc.ParseCPU(text)
		if err != nil {
			return err
		}
		cur := n.universe.Resources()
		cur.CPUMilli = cpu
		return n.universe.UpdateResources(cur)
	default:
		return errors.New("permission denied: read-only file")
	}
}

func (n *vnode) stat() Stat {
	now := uint32(time.Now().Unix())
	mode := uint32(0444)
	var length uint64
	if n.isDir() {
		mode = DMDIR | 0555
	} else {
		switch n.kind {
		case kindCtlFile, kindLimitMemFile, kindLimitCPUFile:
			mode = 0666
		}
		length = uint64(len(n.readBytes()))
	}
	name := n.name
	if name == "" {
		name = "/"
	}
	return Stat{
		Qid:    n.qid(),
		Mode:   mode,
		Atime:  now,
		Mtime:  now,
		Length: length,
		Name:   name,
		UID:    "planb",
		GID:    "planb",
		MUID:   "planb",
	}
}

func (n *vnode) children() []*vnode {
	switch n.kind {
	case kindUniverseDir:
		return []*vnode{
			{kind: kindCtlFile, universe: n.universe, name: "ctl", parent: n},
			{kind: kindLimitsDir, universe: n.universe, name: "limits", parent: n},
			{kind: kindSrvDir, universe: n.universe, name: "srv", parent: n},
			{kind: kindStatusFile, universe: n.universe, name: "status", parent: n},
			{kind: kindUniversesDir, universe: n.universe, name: "universes", parent: n},
		}
	case kindLimitsDir:
		return []*vnode{
			{kind: kindLimitAvailFile, universe: n.universe, name: "available", parent: n},
			{kind: kindLimitCPUFile, universe: n.universe, name: "cpu", parent: n},
			{kind: kindLimitMemFile, universe: n.universe, name: "memory", parent: n},
		}
	case kindUniversesDir:
		kids := n.universe.Children()
		out := make([]*vnode, 0, len(kids))
		for _, c := range kids {
			out = append(out, &vnode{kind: kindUniverseDir, universe: c, name: c.Name(), parent: n})
		}
		return out
	case kindSrvDir:
		svcs := n.universe.Services()
		names := make([]string, 0, len(svcs))
		for k := range svcs {
			names = append(names, k)
		}
		sort.Strings(names)
		out := make([]*vnode, 0, len(names))
		for _, name := range names {
			out = append(out, &vnode{kind: kindSrvFile, universe: n.universe, svcName: name, name: name, parent: n})
		}
		return out
	default:
		return nil
	}
}

func (n *vnode) walkOne(elem string) (*vnode, bool) {
	if elem == "." || elem == "" {
		return n, true
	}
	if elem == ".." {
		if n.parent != nil {
			return n.parent, true
		}
		return n, true
	}
	for _, c := range n.children() {
		if c.name == elem {
			return c, true
		}
	}
	return nil, false
}

// Server serves a recursive Universe tree over the 9P2000 wire protocol.
type Server struct {
	root *universe.Universe
}

func NewServer(root *universe.Universe) *Server {
	return &Server{root: root}
}

// Serve accepts incoming 9P2000 connections on a net.Listener (Unix socket or TCP).
func (s *Server) Serve(ln net.Listener) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		go s.ServeConn(conn)
	}
}

// ServeConn handles a single 9P2000 client session until EOF or transport error.
func (s *Server) ServeConn(conn net.Conn) {
	defer conn.Close()

	msize := uint32(DefaultMsize)
	fids := make(map[uint32]*vnode)
	dirSnapshots := make(map[uint32][]byte)

	sendError := func(tag uint16, err error) error {
		var e enc
		e.str(err.Error())
		return writeFrame(conn, Rerror, tag, e.buf)
	}

	for {
		fr, err := readFrame(conn, msize)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return
			}
			return
		}

		d := dec{b: fr.payload}
		switch fr.msgType {
		case Tversion:
			reqMsize := d.u32()
			ver := d.str()
			if d.err != nil {
				_ = sendError(fr.tag, d.err)
				continue
			}
			if reqMsize < msize && reqMsize >= 4096 {
				msize = reqMsize
			}
			respVer := "unknown"
			if strings.HasPrefix(ver, "9P2000") {
				respVer = ProtocolVersion
			}
			// Tversion resets all active fids per 9P2000 spec.
			fids = make(map[uint32]*vnode)
			dirSnapshots = make(map[uint32][]byte)
			var e enc
			e.u32(msize)
			e.str(respVer)
			if err := writeFrame(conn, Rversion, fr.tag, e.buf); err != nil {
				return
			}

		case Tattach:
			fid := d.u32()
			_ = d.u32() // afid
			_ = d.str() // uname
			_ = d.str() // aname
			if d.err != nil {
				_ = sendError(fr.tag, d.err)
				continue
			}
			rootNode := &vnode{kind: kindUniverseDir, universe: s.root, name: "/"}
			fids[fid] = rootNode
			var e enc
			e.qid(rootNode.qid())
			if err := writeFrame(conn, Rattach, fr.tag, e.buf); err != nil {
				return
			}

		case Twalk:
			fid := d.u32()
			newfid := d.u32()
			nwname := int(d.u16())
			names := make([]string, nwname)
			for i := 0; i < nwname; i++ {
				names[i] = d.str()
			}
			if d.err != nil {
				_ = sendError(fr.tag, d.err)
				continue
			}
			cur, ok := fids[fid]
			if !ok {
				_ = sendError(fr.tag, fmt.Errorf("unknown fid %d", fid))
				continue
			}
			if nwname == 0 {
				fids[newfid] = cur
				var e enc
				e.u16(0)
				if err := writeFrame(conn, Rwalk, fr.tag, e.buf); err != nil {
					return
				}
				continue
			}

			qids := make([]Qid, 0, nwname)
			node := cur
			for _, elem := range names {
				next, found := node.walkOne(elem)
				if !found {
					break
				}
				node = next
				qids = append(qids, node.qid())
			}
			if len(qids) == 0 {
				_ = sendError(fr.tag, fmt.Errorf("file not found: %s", names[0]))
				continue
			}
			if len(qids) == nwname {
				fids[newfid] = node
			}
			var e enc
			e.u16(uint16(len(qids)))
			for _, q := range qids {
				e.qid(q)
			}
			if err := writeFrame(conn, Rwalk, fr.tag, e.buf); err != nil {
				return
			}

		case Topen:
			fid := d.u32()
			mode := d.u8()
			if d.err != nil {
				_ = sendError(fr.tag, d.err)
				continue
			}
			node, ok := fids[fid]
			if !ok {
				_ = sendError(fr.tag, fmt.Errorf("unknown fid %d", fid))
				continue
			}
			access := mode & 0x03
			if (access == OWRITE || access == ORDWR || (mode&OTRUNC) != 0) && !node.isWritable() {
				_ = sendError(fr.tag, errors.New("permission denied: read-only file"))
				continue
			}
			delete(dirSnapshots, fid)
			var e enc
			e.qid(node.qid())
			e.u32(msize - 24)
			if err := writeFrame(conn, Ropen, fr.tag, e.buf); err != nil {
				return
			}

		case Tread:
			fid := d.u32()
			offset := d.u64()
			count := d.u32()
			if d.err != nil {
				_ = sendError(fr.tag, d.err)
				continue
			}
			node, ok := fids[fid]
			if !ok {
				_ = sendError(fr.tag, fmt.Errorf("unknown fid %d", fid))
				continue
			}
			var slice []byte
			if node.isDir() {
				if offset == 0 {
					var buf []byte
					for _, child := range node.children() {
						buf = append(buf, encodeStat(child.stat())...)
					}
					dirSnapshots[fid] = buf
				}
				data := dirSnapshots[fid]
				if offset < uint64(len(data)) {
					pos := int(offset)
					limit := pos + int(count)
					if limit > len(data) {
						limit = len(data)
					}
					end := pos
					for end+2 <= limit {
						recLen := 2 + int(data[end]) + int(data[end+1])<<8
						if end+recLen > limit {
							break
						}
						end += recLen
					}
					slice = data[pos:end]
				}
			} else {
				data := node.readBytes()
				if offset < uint64(len(data)) {
					end := offset + uint64(count)
					if end > uint64(len(data)) {
						end = uint64(len(data))
					}
					slice = data[offset:end]
				}
			}
			var e enc
			e.u32(uint32(len(slice)))
			e.buf = append(e.buf, slice...)
			if err := writeFrame(conn, Rread, fr.tag, e.buf); err != nil {
				return
			}

		case Twrite:
			fid := d.u32()
			_ = d.u64() // offset
			count := d.u32()
			if d.err != nil || uint32(len(d.b)) < count {
				_ = sendError(fr.tag, io.ErrUnexpectedEOF)
				continue
			}
			payload := d.b[:count]
			node, ok := fids[fid]
			if !ok {
				_ = sendError(fr.tag, fmt.Errorf("unknown fid %d", fid))
				continue
			}
			if err := node.writeBytes(payload); err != nil {
				_ = sendError(fr.tag, err)
				continue
			}
			var e enc
			e.u32(count)
			if err := writeFrame(conn, Rwrite, fr.tag, e.buf); err != nil {
				return
			}

		case Tstat:
			fid := d.u32()
			if d.err != nil {
				_ = sendError(fr.tag, d.err)
				continue
			}
			node, ok := fids[fid]
			if !ok {
				_ = sendError(fr.tag, fmt.Errorf("unknown fid %d", fid))
				continue
			}
			stBytes := encodeStat(node.stat())
			var e enc
			e.u16(uint16(len(stBytes)))
			e.buf = append(e.buf, stBytes...)
			if err := writeFrame(conn, Rstat, fr.tag, e.buf); err != nil {
				return
			}

		case Tclunk:
			fid := d.u32()
			delete(fids, fid)
			delete(dirSnapshots, fid)
			if err := writeFrame(conn, Rclunk, fr.tag, nil); err != nil {
				return
			}

		case Tflush:
			if err := writeFrame(conn, Rflush, fr.tag, nil); err != nil {
				return
			}

		case Twstat:
			fid := d.u32()
			_ = decodeStat(&d)
			if d.err != nil {
				_ = sendError(fr.tag, d.err)
				continue
			}
			node, ok := fids[fid]
			if !ok {
				_ = sendError(fr.tag, fmt.Errorf("unknown fid %d", fid))
				continue
			}
			if !node.isWritable() {
				_ = sendError(fr.tag, errors.New("permission denied: read-only file"))
				continue
			}
			if err := writeFrame(conn, Rwstat, fr.tag, nil); err != nil {
				return
			}

		default:
			_ = sendError(fr.tag, fmt.Errorf("unsupported 9P message type %d", fr.msgType))
		}
	}
}
