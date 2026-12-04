package fs9p

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
)

const (
	ProtocolVersion = "9P2000"
	DefaultMsize    = 65536
	NoTag           = uint16(0xFFFF)
	NoFid           = uint32(0xFFFFFFFF)

	// 9P2000 message types
	Tversion = 100
	Rversion = 101
	Tauth    = 102
	Rauth    = 103
	Tattach  = 104
	Rattach  = 105
	Rerror   = 107
	Tflush   = 108
	Rflush   = 109
	Twalk    = 110
	Rwalk    = 111
	Topen    = 112
	Ropen    = 113
	Tcreate  = 114
	Rcreate  = 115
	Tread    = 116
	Rread    = 117
	Twrite   = 118
	Rwrite   = 119
	Tclunk   = 120
	Rclunk   = 121
	Tremove  = 122
	Rremove  = 123
	Tstat    = 124
	Rstat    = 125
	Twstat   = 126
	Rwstat   = 127

	// Qid types
	QTDIR  = 0x80
	QTFILE = 0x00

	// Stat mode bits
	DMDIR = 0x80000000

	// Open modes
	OREAD  = 0
	OWRITE = 1
	ORDWR  = 2
	OTRUNC = 0x10
)

var (
	ErrProtocol = errors.New("9p: protocol error")
)

type Qid struct {
	Type uint8
	Vers uint32
	Path uint64
}

type Stat struct {
	Type   uint16
	Dev    uint32
	Qid    Qid
	Mode   uint32
	Atime  uint32
	Mtime  uint32
	Length uint64
	Name   string
	UID    string
	GID    string
	MUID   string
}

func qidPath(key string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	return h.Sum64()
}

type frame struct {
	msgType uint8
	tag     uint16
	payload []byte
}

func readFrame(r io.Reader, maxSize uint32) (frame, error) {
	var hdr [7]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return frame{}, err
	}
	size := binary.LittleEndian.Uint32(hdr[0:4])
	if size < 7 || (maxSize > 0 && size > maxSize) {
		return frame{}, fmt.Errorf("%w: invalid message size %d", ErrProtocol, size)
	}
	payload := make([]byte, size-7)
	if len(payload) > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return frame{}, err
		}
	}
	return frame{
		msgType: hdr[4],
		tag:     binary.LittleEndian.Uint16(hdr[5:7]),
		payload: payload,
	}, nil
}

func writeFrame(w io.Writer, msgType uint8, tag uint16, payload []byte) error {
	total := uint32(7 + len(payload))
	buf := make([]byte, total)
	binary.LittleEndian.PutUint32(buf[0:4], total)
	buf[4] = msgType
	binary.LittleEndian.PutUint16(buf[5:7], tag)
	copy(buf[7:], payload)
	_, err := w.Write(buf)
	return err
}

// Binary encoder helper
type enc struct {
	buf []byte
}

func (e *enc) u8(v uint8)  { e.buf = append(e.buf, v) }
func (e *enc) u16(v uint16) { e.buf = binary.LittleEndian.AppendUint16(e.buf, v) }
func (e *enc) u32(v uint32) { e.buf = binary.LittleEndian.AppendUint32(e.buf, v) }
func (e *enc) u64(v uint64) { e.buf = binary.LittleEndian.AppendUint64(e.buf, v) }
func (e *enc) str(s string) {
	e.u16(uint16(len(s)))
	e.buf = append(e.buf, s...)
}
func (e *enc) qid(q Qid) {
	e.u8(q.Type)
	e.u32(q.Vers)
	e.u64(q.Path)
}

func encodeStat(st Stat) []byte {
	var body enc
	body.u16(st.Type)
	body.u32(st.Dev)
	body.qid(st.Qid)
	body.u32(st.Mode)
	body.u32(st.Atime)
	body.u32(st.Mtime)
	body.u64(st.Length)
	body.str(st.Name)
	body.str(st.UID)
	body.str(st.GID)
	body.str(st.MUID)

	var out enc
	out.u16(uint16(len(body.buf)))
	out.buf = append(out.buf, body.buf...)
	return out.buf
}

// Binary decoder helper
type dec struct {
	b   []byte
	err error
}

func (d *dec) u8() uint8 {
	if d.err != nil || len(d.b) < 1 {
		if d.err == nil {
			d.err = io.ErrUnexpectedEOF
		}
		return 0
	}
	v := d.b[0]
	d.b = d.b[1:]
	return v
}

func (d *dec) u16() uint16 {
	if d.err != nil || len(d.b) < 2 {
		if d.err == nil {
			d.err = io.ErrUnexpectedEOF
		}
		return 0
	}
	v := binary.LittleEndian.Uint16(d.b[:2])
	d.b = d.b[2:]
	return v
}

func (d *dec) u32() uint32 {
	if d.err != nil || len(d.b) < 4 {
		if d.err == nil {
			d.err = io.ErrUnexpectedEOF
		}
		return 0
	}
	v := binary.LittleEndian.Uint32(d.b[:4])
	d.b = d.b[4:]
	return v
}

func (d *dec) u64() uint64 {
	if d.err != nil || len(d.b) < 8 {
		if d.err == nil {
			d.err = io.ErrUnexpectedEOF
		}
		return 0
	}
	v := binary.LittleEndian.Uint64(d.b[:8])
	d.b = d.b[8:]
	return v
}

func (d *dec) str() string {
	n := int(d.u16())
	if d.err != nil || len(d.b) < n {
		if d.err == nil {
			d.err = io.ErrUnexpectedEOF
		}
		return ""
	}
	s := string(d.b[:n])
	d.b = d.b[n:]
	return s
}

func (d *dec) qid() Qid {
	return Qid{
		Type: d.u8(),
		Vers: d.u32(),
		Path: d.u64(),
	}
}

func decodeStat(d *dec) Stat {
	size := int(d.u16())
	if d.err != nil || len(d.b) < size {
		if d.err == nil {
			d.err = io.ErrUnexpectedEOF
		}
		return Stat{}
	}
	sub := dec{b: d.b[:size]}
	d.b = d.b[size:]
	st := Stat{
		Type:   sub.u16(),
		Dev:    sub.u32(),
		Qid:    sub.qid(),
		Mode:   sub.u32(),
		Atime:  sub.u32(),
		Mtime:  sub.u32(),
		Length: sub.u64(),
		Name:   sub.str(),
		UID:    sub.str(),
		GID:    sub.str(),
		MUID:   sub.str(),
	}
	if sub.err != nil {
		d.err = sub.err
	}
	return st
}
