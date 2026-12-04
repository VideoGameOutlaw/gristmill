package store

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"sort"
)

// Meta is one drive's copy of an object's metadata, stored as xl.meta in
// the object's directory. Every drive holding a shard has its own copy;
// they differ only in Index. The byte format is in docs/DESIGN.md.
type Meta struct {
	VersionID   [16]byte
	ModTime     int64 // Unix nanoseconds
	Deleted     bool  // a delete marker: the object does not exist
	Size        int64
	ETag        string
	ContentType string
	UserMeta    map[string]string
	K, M        int
	BlockSize   int64
	Index       int   // shard index stored on this drive
	Dist        []int // Dist[i] is the drive index holding shard i
	DataDir     [16]byte
	Parts       []Part
}

// Part is one part of an object; a simple PUT has a single part 1.
type Part struct {
	Number int
	Size   int64
	ETag   string
}

const (
	metaMagic   = "GMXL"
	metaVersion = 1
	maxString   = 1 << 12
	maxParts    = 10000
)

// newer reports whether a sorts after b: later ModTime, then larger
// VersionID as a tie break.
func (a *Meta) newer(b *Meta) bool {
	if a.ModTime != b.ModTime {
		return a.ModTime > b.ModTime
	}
	return string(a.VersionID[:]) > string(b.VersionID[:])
}

// sameVersion reports whether two copies describe the same version (they
// may differ in Index).
func (a *Meta) sameVersion(b *Meta) bool {
	return a.VersionID == b.VersionID && a.ModTime == b.ModTime
}

type enc struct{ b []byte }

func (e *enc) u8(v uint8)   { e.b = append(e.b, v) }
func (e *enc) u16(v uint16) { e.b = binary.LittleEndian.AppendUint16(e.b, v) }
func (e *enc) u32(v uint32) { e.b = binary.LittleEndian.AppendUint32(e.b, v) }
func (e *enc) i64(v int64)  { e.b = binary.LittleEndian.AppendUint64(e.b, uint64(v)) }
func (e *enc) str(s string) { e.u16(uint16(len(s))); e.b = append(e.b, s...) }

// Encode serialises m. It fails on values the format cannot hold.
func (m *Meta) Encode() ([]byte, error) {
	if m.K < 1 || m.M < 0 || m.K+m.M > 256 || len(m.Dist) != m.K+m.M || m.Index < 0 || m.Index >= m.K+m.M {
		return nil, fmt.Errorf("meta: bad erasure shape %d+%d index %d dist %d", m.K, m.M, m.Index, len(m.Dist))
	}
	if len(m.ETag) > maxString || len(m.ContentType) > maxString || len(m.UserMeta) > 0xffff || len(m.Parts) > maxParts {
		return nil, errors.New("meta: field too long")
	}
	if m.BlockSize <= 0 || m.BlockSize > 1<<30 || m.Size < 0 {
		return nil, errors.New("meta: bad size")
	}
	e := &enc{}
	e.b = append(e.b, metaMagic...)
	e.u16(metaVersion)
	flags := uint16(0)
	if m.Deleted {
		flags |= 1
	}
	e.u16(flags)
	e.b = append(e.b, m.VersionID[:]...)
	e.i64(m.ModTime)
	e.i64(m.Size)
	e.str(m.ETag)
	e.str(m.ContentType)
	keys := make([]string, 0, len(m.UserMeta))
	for k := range m.UserMeta {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	e.u16(uint16(len(keys)))
	for _, k := range keys {
		if len(k) > maxString || len(m.UserMeta[k]) > maxString {
			return nil, errors.New("meta: user metadata too long")
		}
		e.str(k)
		e.str(m.UserMeta[k])
	}
	e.u16(uint16(m.K))
	e.u16(uint16(m.M))
	e.u32(uint32(m.BlockSize))
	e.u16(uint16(m.Index))
	for _, d := range m.Dist {
		if d < 0 || d > 0xffff {
			return nil, errors.New("meta: drive index out of range")
		}
		e.u16(uint16(d))
	}
	e.b = append(e.b, m.DataDir[:]...)
	e.u16(uint16(len(m.Parts)))
	var total int64
	for _, p := range m.Parts {
		if p.Number < 1 || p.Number > maxParts || p.Size < 0 || len(p.ETag) > maxString {
			return nil, errors.New("meta: bad part")
		}
		e.u32(uint32(p.Number))
		e.i64(p.Size)
		e.str(p.ETag)
		total += p.Size
	}
	if !m.Deleted && total != m.Size {
		return nil, errors.New("meta: part sizes do not add up")
	}
	e.u32(crc32.Checksum(e.b, castagnoli))
	return e.b, nil
}

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// ErrCorruptMeta is returned for any xl.meta that fails to decode.
var ErrCorruptMeta = errors.New("meta: corrupt")

type dec struct {
	b   []byte
	bad bool
}

func (d *dec) take(n int) []byte {
	if d.bad || n > len(d.b) {
		d.bad = true
		return make([]byte, n)
	}
	v := d.b[:n]
	d.b = d.b[n:]
	return v
}
func (d *dec) u16() uint16 { return binary.LittleEndian.Uint16(d.take(2)) }
func (d *dec) u32() uint32 { return binary.LittleEndian.Uint32(d.take(4)) }
func (d *dec) i64() int64  { return int64(binary.LittleEndian.Uint64(d.take(8))) }
func (d *dec) str() string { return string(d.take(int(d.u16()))) }

// DecodeMeta parses xl.meta. The checksum is checked first and every count
// and length is bounded, so damaged or hostile input yields ErrCorruptMeta
// rather than a panic or a large allocation.
func DecodeMeta(b []byte) (*Meta, error) {
	if len(b) < 8 || string(b[:4]) != metaMagic {
		return nil, ErrCorruptMeta
	}
	body := b[:len(b)-4]
	if crc32.Checksum(body, castagnoli) != binary.LittleEndian.Uint32(b[len(b)-4:]) {
		return nil, ErrCorruptMeta
	}
	d := &dec{b: body[4:]}
	if d.u16() != metaVersion {
		return nil, fmt.Errorf("%w: unknown format version", ErrCorruptMeta)
	}
	flags := d.u16()
	m := &Meta{Deleted: flags&1 != 0}
	if flags&^1 != 0 {
		return nil, ErrCorruptMeta
	}
	copy(m.VersionID[:], d.take(16))
	m.ModTime = d.i64()
	m.Size = d.i64()
	m.ETag = d.str()
	m.ContentType = d.str()
	if n := int(d.u16()); n > 0 {
		m.UserMeta = map[string]string{}
		for i := 0; i < n && !d.bad; i++ {
			k := d.str()
			m.UserMeta[k] = d.str()
		}
	}
	m.K = int(d.u16())
	m.M = int(d.u16())
	m.BlockSize = int64(d.u32())
	m.Index = int(d.u16())
	if d.bad || m.K < 1 || m.K+m.M > 256 || m.Index >= m.K+m.M || m.BlockSize == 0 || m.BlockSize > 1<<30 || m.Size < 0 {
		return nil, ErrCorruptMeta
	}
	m.Dist = make([]int, m.K+m.M)
	for i := range m.Dist {
		m.Dist[i] = int(d.u16())
	}
	copy(m.DataDir[:], d.take(16))
	np := int(d.u16())
	if np > maxParts {
		return nil, ErrCorruptMeta
	}
	var total int64
	for i := 0; i < np && !d.bad; i++ {
		p := Part{Number: int(d.u32()), Size: d.i64(), ETag: d.str()}
		if p.Number < 1 || p.Number > maxParts || p.Size < 0 || total+p.Size < total {
			return nil, ErrCorruptMeta
		}
		total += p.Size
		m.Parts = append(m.Parts, p)
	}
	if d.bad || len(d.b) != 0 || (!m.Deleted && total != m.Size) {
		return nil, ErrCorruptMeta
	}
	return m, nil
}
