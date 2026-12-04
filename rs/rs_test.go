package rs

import (
	"bytes"
	"errors"
	"math/rand"
	"testing"

	"github.com/VideoGameOutlaw/gristmill/internal/refrs"
)

func randShards(r *rand.Rand, k, m, n int) [][]byte {
	s := make([][]byte, k+m)
	for i := range s {
		s[i] = make([]byte, n)
		if i < k {
			r.Read(s[i])
		}
	}
	return s
}

// Property: for random shapes and random erasure patterns of up to m shards,
// reconstruction returns the original shards, and parity equals the slow
// reference code byte for byte.
func TestRandomShapesAgainstReference(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	iters := 400
	if testing.Short() {
		iters = 100
	}
	for it := 0; it < iters; it++ {
		k := 1 + r.Intn(16)
		m := r.Intn(9)
		if it%50 == 0 {
			k, m = 200+r.Intn(40), 16 // wide codes exercise large field elements
		}
		n := 1 + r.Intn(64)
		c, err := New(k, m)
		if err != nil {
			t.Fatal(err)
		}
		shards := randShards(r, k, m, n)
		if err := c.Encode(shards); err != nil {
			t.Fatal(err)
		}
		want := refrs.Encode(shards[:k], m)
		for i := range want {
			if !bytes.Equal(want[i], shards[i]) {
				t.Fatalf("%d+%d: shard %d differs from reference", k, m, i)
			}
		}
		if ok, _ := c.Verify(shards); !ok {
			t.Fatalf("%d+%d: verify failed", k, m)
		}
		lose := r.Intn(m + 1)
		damaged := make([][]byte, k+m)
		copy(damaged, shards)
		for _, i := range r.Perm(k + m)[:lose] {
			damaged[i] = nil
		}
		if lose > 0 && it%2 == 0 {
			got, err := refrs.Decode(damaged, k)
			if err != nil {
				t.Fatal(err)
			}
			for j := 0; j < k; j++ {
				if !bytes.Equal(got[j], shards[j]) {
					t.Fatalf("reference decode wrong")
				}
			}
		}
		if err := c.Reconstruct(damaged); err != nil {
			t.Fatalf("%d+%d lose %d: %v", k, m, lose, err)
		}
		for i := range shards {
			if !bytes.Equal(damaged[i], shards[i]) {
				t.Fatalf("%d+%d lose %d: shard %d wrong after reconstruct", k, m, lose, i)
			}
		}
	}
}

// Every erasure pattern of exactly m shards for a few shapes.
func TestAllErasurePatterns(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	for _, sh := range [][2]int{{4, 2}, {3, 3}, {6, 3}, {5, 4}} {
		k, m := sh[0], sh[1]
		c, _ := New(k, m)
		shards := randShards(r, k, m, 33)
		c.Encode(shards)
		for mask := 0; mask < 1<<(k+m); mask++ {
			lost := 0
			for b := mask; b != 0; b &= b - 1 {
				lost++
			}
			if lost > m {
				continue
			}
			d := make([][]byte, k+m)
			for i := range d {
				if mask&(1<<i) == 0 {
					d[i] = append([]byte(nil), shards[i]...)
				}
			}
			dataOnly := mask%3 == 0
			var err error
			if dataOnly {
				err = c.ReconstructData(d)
			} else {
				err = c.Reconstruct(d)
			}
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < k+m; i++ {
				if dataOnly && i >= k && mask&(1<<i) != 0 {
					if d[i] != nil {
						t.Fatal("ReconstructData filled parity")
					}
					continue
				}
				if !bytes.Equal(d[i], shards[i]) {
					t.Fatalf("%d+%d mask %b shard %d", k, m, mask, i)
				}
			}
		}
	}
}

func TestTooManyErasuresFailCleanly(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	for it := 0; it < 100; it++ {
		k, m := 1+r.Intn(10), r.Intn(5)
		c, _ := New(k, m)
		shards := randShards(r, k, m, 16)
		c.Encode(shards)
		d := make([][]byte, k+m)
		copy(d, shards)
		lose := m + 1 + r.Intn(k)
		if lose > k+m {
			lose = k + m
		}
		for _, i := range r.Perm(k + m)[:lose] {
			d[i] = nil
		}
		before := make([][]byte, len(d))
		copy(before, d)
		if err := c.Reconstruct(d); !errors.Is(err, ErrTooFewShards) {
			t.Fatalf("lose %d of %d+%d: err %v", lose, k, m, err)
		}
		for i := range d {
			if (d[i] == nil) != (before[i] == nil) {
				t.Fatal("failed reconstruct modified shards")
			}
		}
	}
}

func TestKnownParity(t *testing.T) {
	// 2+1: the parity row is [1/(2^0), 1/(2^1)] = [inv(2), inv(3)] = [0x8e, 0xf4].
	c, _ := New(2, 1)
	if c.Coefficient(2, 0) != 0x8e || c.Coefficient(2, 1) != 0xf4 {
		t.Fatalf("coefficients %#x %#x", c.Coefficient(2, 0), c.Coefficient(2, 1))
	}
	s := [][]byte{{1, 0, 2}, {0, 1, 2}, make([]byte, 3)}
	c.Encode(s)
	// 2*0x8e = 1, 2*0xf4 = 0xf5 (0x1e8 ^ 0x11d), so 0x8e*2 ^ 0xf4*2 = 0xf4.
	if !bytes.Equal(s[2], []byte{0x8e, 0xf4, 0xf4}) {
		t.Fatalf("parity %x", s[2])
	}
}

func TestBadShapes(t *testing.T) {
	for _, sh := range [][2]int{{0, 1}, {1, -1}, {200, 57}} {
		if _, err := New(sh[0], sh[1]); err == nil {
			t.Fatalf("%v accepted", sh)
		}
	}
	c, _ := New(2, 2)
	if err := c.Reconstruct([][]byte{{1}, {1, 2}, nil, nil}); !errors.Is(err, ErrShardSize) {
		t.Fatal(err)
	}
}

func FuzzReconstruct(f *testing.F) {
	f.Add([]byte("hello, mill"), uint8(4), uint8(2), uint16(0b010010))
	f.Fuzz(func(t *testing.T, data []byte, kk, mm uint8, mask uint16) {
		k, m := 1+int(kk%10), int(mm%6)
		c, _ := New(k, m)
		n := (len(data) + k - 1) / k
		if n == 0 {
			n = 1
		}
		s := make([][]byte, k+m)
		for i := range s {
			s[i] = make([]byte, n)
			if i < k {
				lo := i * n
				if lo < len(data) {
					copy(s[i], data[lo:])
				}
			}
		}
		c.Encode(s)
		d := make([][]byte, k+m)
		lost := 0
		for i := range d {
			if mask&(1<<i) != 0 {
				lost++
			} else {
				d[i] = s[i]
			}
		}
		err := c.Reconstruct(d)
		if lost > m {
			if !errors.Is(err, ErrTooFewShards) {
				t.Fatalf("lost %d > %d: %v", lost, m, err)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		for i := range s {
			if !bytes.Equal(d[i], s[i]) {
				t.Fatalf("shard %d", i)
			}
		}
	})
}
