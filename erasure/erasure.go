// Package erasure streams objects through the Reed-Solomon codec in stripes
// and frames every shard block with a CRC-32C so that bit rot is detected
// before decoding.
//
// An object is cut into blocks of BlockSize bytes (the last may be shorter).
// Each block is split into K data shards of ceil(len/K) bytes, zero padded,
// and M parity shards are computed. Shard file i holds, for every block in
// order, a 4-byte little-endian CRC-32C of the shard block followed by the
// shard block itself. All shard files of an object have the same size.
package erasure

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"

	"github.com/VideoGameOutlaw/gristmill/rs"
)

// DefaultBlockSize is the stripe width used by the store.
const DefaultBlockSize = 1 << 20

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// Checksum is the bit-rot checksum of a shard block.
func Checksum(b []byte) uint32 { return crc32.Checksum(b, castagnoli) }

// ErrReadQuorum is returned when fewer than K shards of a block are intact.
var ErrReadQuorum = errors.New("erasure: fewer than k intact shards")

// Layout describes how an object of a given size is striped.
type Layout struct {
	K, M      int
	BlockSize int64
}

// ShardBlock is the length of one shard of a block of n bytes.
func (l Layout) ShardBlock(n int64) int64 { return (n + int64(l.K) - 1) / int64(l.K) }

// ShardFileSize is the size of each shard file for an object of size bytes.
func (l Layout) ShardFileSize(size int64) int64 {
	full := size / l.BlockSize
	n := full * (4 + l.ShardBlock(l.BlockSize))
	if rem := size % l.BlockSize; rem > 0 {
		n += 4 + l.ShardBlock(rem)
	}
	return n
}

// blockLen returns the payload length of block b of an object.
func (l Layout) blockLen(size int64, b int64) int64 {
	if (b+1)*l.BlockSize <= size {
		return l.BlockSize
	}
	return size - b*l.BlockSize
}

// Encoder writes erasure-coded shard files.
type Encoder struct {
	L     Layout
	codec *rs.Codec
}

// NewEncoder returns an encoder for the layout.
func NewEncoder(l Layout) (*Encoder, error) {
	if l.BlockSize <= 0 {
		return nil, fmt.Errorf("erasure: block size %d", l.BlockSize)
	}
	c, err := rs.New(l.K, l.M)
	if err != nil {
		return nil, err
	}
	return &Encoder{L: l, codec: c}, nil
}

// Encode reads r to EOF and writes K+M shard streams. A nil writer is
// skipped (its drive is offline). A writer that fails is recorded in errs
// and skipped from then on; encoding continues for the others. It returns
// the number of bytes read; err is set only when reading r fails.
func (e *Encoder) Encode(r io.Reader, w []io.Writer) (n int64, errs []error, err error) {
	l := e.L
	errs = make([]error, l.K+l.M)
	buf := make([]byte, l.BlockSize)
	sb := l.ShardBlock(l.BlockSize)
	shards := make([][]byte, l.K+l.M)
	backing := make([]byte, int64(l.K+l.M)*(4+sb))
	for {
		got, rerr := io.ReadFull(r, buf)
		if got > 0 {
			n += int64(got)
			s := l.ShardBlock(int64(got))
			for i := range shards {
				frame := backing[int64(i)*(4+sb) : int64(i)*(4+sb)+4+s]
				shards[i] = frame[4:]
				if i < l.K {
					lo := int64(i) * s
					hi := min(lo+s, int64(got))
					c := 0
					if lo < int64(got) {
						c = copy(shards[i], buf[lo:hi])
					}
					clear(shards[i][c:])
				}
			}
			if cerr := e.codec.Encode(shards); cerr != nil {
				return n, errs, cerr
			}
			for i, sh := range shards {
				if w[i] == nil || errs[i] != nil {
					continue
				}
				frame := sh[:len(sh):len(sh)]
				full := backing[int64(i)*(4+sb) : int64(i)*(4+sb)+4+s]
				binary.LittleEndian.PutUint32(full, Checksum(frame))
				if _, werr := w[i].Write(full); werr != nil {
					errs[i] = werr
				}
			}
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			return n, errs, nil
		}
		if rerr != nil {
			return n, errs, rerr
		}
	}
}

// Decoder reads byte ranges of an object from shard files.
type Decoder struct {
	L     Layout
	codec *rs.Codec
}

// NewDecoder returns a decoder for the layout.
func NewDecoder(l Layout) (*Decoder, error) {
	e, err := NewEncoder(l)
	if err != nil {
		return nil, err
	}
	return &Decoder{L: l, codec: e.codec}, nil
}

// readShardBlock reads block b of shard file r and checks its checksum.
func (d *Decoder) readShardBlock(r io.ReaderAt, size, b int64, buf []byte) ([]byte, bool) {
	s := d.L.ShardBlock(d.L.blockLen(size, b))
	off := b * (4 + d.L.ShardBlock(d.L.BlockSize))
	frame := buf[:4+s]
	if _, err := r.ReadAt(frame, off); err != nil {
		return nil, false
	}
	if binary.LittleEndian.Uint32(frame) != Checksum(frame[4:]) {
		return nil, false
	}
	return frame[4:], true
}

// ReadRange writes bytes [off, off+length) of an object of the given size
// to w. readers[i] is shard file i or nil when unavailable. Shards are tried
// data first; a shard that fails to read or fails its checksum is marked in
// bad and not used again. If any block has fewer than K intact shards it
// returns ErrReadQuorum; bytes of earlier blocks may already be written.
func (d *Decoder) ReadRange(readers []io.ReaderAt, size, off, length int64, w io.Writer) (bad []bool, err error) {
	l := d.L
	bad = make([]bool, l.K+l.M)
	if length <= 0 {
		return bad, nil
	}
	if off < 0 || off+length > size {
		return bad, fmt.Errorf("erasure: range %d+%d outside %d", off, length, size)
	}
	sb := l.ShardBlock(l.BlockSize)
	bufs := make([][]byte, l.K+l.M)
	for i := range bufs {
		bufs[i] = make([]byte, 4+sb)
	}
	shards := make([][]byte, l.K+l.M)
	out := make([]byte, l.BlockSize)
	for b := off / l.BlockSize; b*l.BlockSize < off+length; b++ {
		clear(shards)
		have := 0
		for i := 0; i < l.K+l.M && have < l.K; i++ {
			if readers[i] == nil || bad[i] {
				continue
			}
			s, ok := d.readShardBlock(readers[i], size, b, bufs[i])
			if !ok {
				bad[i] = true
				continue
			}
			shards[i] = s
			have++
		}
		if have < l.K {
			return bad, ErrReadQuorum
		}
		if err := d.codec.ReconstructData(shards); err != nil {
			return bad, err
		}
		n := l.blockLen(size, b)
		s := l.ShardBlock(n)
		for i := 0; i < l.K; i++ {
			lo := int64(i) * s
			if lo >= n {
				break
			}
			copy(out[lo:min(lo+s, n)], shards[i])
		}
		start := b * l.BlockSize
		lo := max(off, start) - start
		hi := min(off+length, start+n) - start
		if _, err := w.Write(out[lo:hi]); err != nil {
			return bad, err
		}
	}
	return bad, nil
}

// VerifyShard checks every block checksum of one shard file and that the
// file has the expected length. It reads the whole file.
func (d *Decoder) VerifyShard(r io.ReaderAt, size int64) bool {
	if r == nil {
		return false
	}
	buf := make([]byte, 4+d.L.ShardBlock(d.L.BlockSize))
	blocks := (size + d.L.BlockSize - 1) / d.L.BlockSize
	for b := int64(0); b < blocks; b++ {
		if _, ok := d.readShardBlock(r, size, b, buf); !ok {
			return false
		}
	}
	// Nothing may follow the last block.
	var one [1]byte
	n, _ := r.ReadAt(one[:], d.L.ShardFileSize(size))
	return n == 0
}

// Rebuild regenerates shard files. readers are the sources (nil or listed
// in targets means not used); for every i in targets it writes a complete
// shard file to w[i]. It needs K intact sources for every block.
func (d *Decoder) Rebuild(readers []io.ReaderAt, size int64, targets []int, w []io.Writer) error {
	l := d.L
	skip := make([]bool, l.K+l.M)
	for _, t := range targets {
		skip[t] = true
	}
	sb := l.ShardBlock(l.BlockSize)
	bufs := make([][]byte, l.K+l.M)
	for i := range bufs {
		bufs[i] = make([]byte, 4+sb)
	}
	shards := make([][]byte, l.K+l.M)
	frame := make([]byte, 4+sb)
	blocks := (size + l.BlockSize - 1) / l.BlockSize
	for b := int64(0); b < blocks; b++ {
		clear(shards)
		have := 0
		for i := 0; i < l.K+l.M && have < l.K; i++ {
			if readers[i] == nil || skip[i] {
				continue
			}
			s, ok := d.readShardBlock(readers[i], size, b, bufs[i])
			if !ok {
				continue
			}
			shards[i] = s
			have++
		}
		if have < l.K {
			return ErrReadQuorum
		}
		if err := d.codec.Reconstruct(shards); err != nil {
			return err
		}
		for _, t := range targets {
			s := shards[t]
			binary.LittleEndian.PutUint32(frame, Checksum(s))
			copy(frame[4:], s)
			if _, err := w[t].Write(frame[:4+len(s)]); err != nil {
				return err
			}
		}
	}
	return nil
}

// BlockOK reports whether block b of a shard file is present and intact.
func (d *Decoder) BlockOK(r io.ReaderAt, size, b int64) bool {
	buf := make([]byte, 4+d.L.ShardBlock(d.L.BlockSize))
	_, ok := d.readShardBlock(r, size, b, buf)
	return ok
}
