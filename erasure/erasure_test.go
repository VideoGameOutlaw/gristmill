package erasure

import (
	"bytes"
	"errors"
	"io"
	"math/rand"
	"testing"
)

func encode(t *testing.T, l Layout, data []byte) [][]byte {
	t.Helper()
	e, err := NewEncoder(l)
	if err != nil {
		t.Fatal(err)
	}
	bufs := make([]*bytes.Buffer, l.K+l.M)
	ws := make([]io.Writer, l.K+l.M)
	for i := range bufs {
		bufs[i] = new(bytes.Buffer)
		ws[i] = bufs[i]
	}
	n, errs, err := e.Encode(bytes.NewReader(data), ws)
	if err != nil || n != int64(len(data)) {
		t.Fatal(n, err)
	}
	out := make([][]byte, len(bufs))
	for i, b := range bufs {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		out[i] = b.Bytes()
		if int64(len(out[i])) != l.ShardFileSize(int64(len(data))) {
			t.Fatalf("shard %d size %d want %d", i, len(out[i]), l.ShardFileSize(int64(len(data))))
		}
	}
	return out
}

func readers(files [][]byte) []io.ReaderAt {
	r := make([]io.ReaderAt, len(files))
	for i, f := range files {
		if f != nil {
			r[i] = bytes.NewReader(f)
		}
	}
	return r
}

func TestRoundTripRangesAndLoss(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	for it := 0; it < 60; it++ {
		l := Layout{K: 1 + r.Intn(8), M: r.Intn(4), BlockSize: int64(1 + r.Intn(300))}
		size := r.Intn(2000)
		if it%10 == 0 {
			size = 0
		}
		data := make([]byte, size)
		r.Read(data)
		files := encode(t, l, data)
		for _, i := range r.Perm(l.K + l.M)[:r.Intn(l.M+1)] {
			files[i] = nil
		}
		d, _ := NewDecoder(l)
		for q := 0; q < 10; q++ {
			off, length := int64(0), int64(size)
			if size > 0 && q > 0 {
				off = int64(r.Intn(size))
				length = int64(r.Intn(size-int(off)) + 1)
			}
			var out bytes.Buffer
			if _, err := d.ReadRange(readers(files), int64(size), off, length, &out); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(out.Bytes(), data[off:off+length]) {
				t.Fatalf("%+v size %d range %d+%d wrong", l, size, off, length)
			}
		}
	}
}

func TestBitRotIsDetectedAndBypassed(t *testing.T) {
	l := Layout{K: 4, M: 2, BlockSize: 64}
	data := bytes.Repeat([]byte("grist for the mill. "), 40)
	files := encode(t, l, data)
	d, _ := NewDecoder(l)
	// Flip one bit in data shard 1 and the checksum of shard 2.
	files[1][4+3] ^= 0x10
	files[2][1] ^= 0x01
	if d.VerifyShard(bytes.NewReader(files[1]), int64(len(data))) {
		t.Fatal("flipped bit not detected")
	}
	if !d.VerifyShard(bytes.NewReader(files[0]), int64(len(data))) {
		t.Fatal("good shard rejected")
	}
	var out bytes.Buffer
	bad, err := d.ReadRange(readers(files), int64(len(data)), 0, int64(len(data)), &out)
	if err != nil || !bytes.Equal(out.Bytes(), data) {
		t.Fatal("read through rot failed", err)
	}
	if !bad[1] || !bad[2] || bad[0] || bad[3] {
		t.Fatalf("bad = %v", bad)
	}
	// A third damaged shard exceeds m.
	files[3][4] ^= 1
	if _, err := d.ReadRange(readers(files), int64(len(data)), 0, int64(len(data)), io.Discard); !errors.Is(err, ErrReadQuorum) {
		t.Fatal(err)
	}
}

func TestRebuildRestoresIdenticalFiles(t *testing.T) {
	l := Layout{K: 3, M: 2, BlockSize: 50}
	data := make([]byte, 777)
	rand.New(rand.NewSource(9)).Read(data)
	files := encode(t, l, data)
	orig := make([][]byte, len(files))
	copy(orig, files)
	damaged := make([][]byte, len(files))
	copy(damaged, files)
	damaged[0] = nil
	damaged[4] = append([]byte(nil), files[4]...)
	damaged[4][100] ^= 0xff
	d, _ := NewDecoder(l)
	out := []*bytes.Buffer{new(bytes.Buffer), nil, nil, nil, new(bytes.Buffer)}
	ws := []io.Writer{out[0], nil, nil, nil, out[4]}
	if err := d.Rebuild(readers(damaged), int64(len(data)), []int{0, 4}, ws); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out[0].Bytes(), orig[0]) || !bytes.Equal(out[4].Bytes(), orig[4]) {
		t.Fatal("rebuilt shard files differ")
	}
}

func TestShardFileSize(t *testing.T) {
	l := Layout{K: 4, M: 2, BlockSize: 10}
	// 25 bytes: two full blocks (shard 3 bytes) and 5 bytes (shard 2 bytes).
	if got := l.ShardFileSize(25); got != 2*(4+3)+(4+2) {
		t.Fatal(got)
	}
	if l.ShardFileSize(0) != 0 || l.ShardFileSize(20) != 14 {
		t.Fatal("sizes")
	}
}
