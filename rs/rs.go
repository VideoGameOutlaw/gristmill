// Package rs is a systematic Reed-Solomon erasure code over GF(256).
//
// A Codec with k data shards and m parity shards turns k equal-length data
// shards into m parity shards. Any k of the k+m shards are enough to
// rebuild all of them, so up to m shards may be lost.
package rs

import (
	"errors"
	"fmt"
	"sync"

	"github.com/VideoGameOutlaw/gristmill/gf256"
)

// ErrTooFewShards is returned when more than m shards are missing.
var ErrTooFewShards = errors.New("rs: too few shards to reconstruct")

// ErrShardSize is returned when present shards differ in length.
var ErrShardSize = errors.New("rs: shards differ in size")

// Codec encodes and reconstructs shards for a fixed k and m. It is safe for
// concurrent use.
type Codec struct {
	k, m int
	gen  matrix
	mu   sync.Mutex
	// inverses caches decode matrices by the bitmask of the rows used.
	inverses map[string]matrix
}

// New returns a codec with k data and m parity shards. k >= 1, m >= 0,
// k+m <= 256.
func New(k, m int) (*Codec, error) {
	if k < 1 || m < 0 || k+m > 256 {
		return nil, fmt.Errorf("rs: invalid shape %d+%d", k, m)
	}
	return &Codec{k: k, m: m, gen: generator(k, m), inverses: map[string]matrix{}}, nil
}

// DataShards returns k.
func (c *Codec) DataShards() int { return c.k }

// ParityShards returns m.
func (c *Codec) ParityShards() int { return c.m }

// Coefficient returns the generator entry for shard row and data column; the
// browser page shows it.
func (c *Codec) Coefficient(row, col int) byte { return c.gen[row][col] }

// Encode fills shards[k:] from shards[:k]. All k+m shards must be allocated
// with the same length.
func (c *Codec) Encode(shards [][]byte) error {
	if len(shards) != c.k+c.m {
		return fmt.Errorf("rs: want %d shards, got %d", c.k+c.m, len(shards))
	}
	n := len(shards[0])
	for _, s := range shards {
		if len(s) != n {
			return ErrShardSize
		}
	}
	for i := 0; i < c.m; i++ {
		out := shards[c.k+i]
		clear(out)
		row := c.gen[c.k+i]
		for j := 0; j < c.k; j++ {
			gf256.MulSliceXor(row[j], shards[j], out)
		}
	}
	return nil
}

// Verify reports whether the parity shards match the data shards.
func (c *Codec) Verify(shards [][]byte) (bool, error) {
	if len(shards) != c.k+c.m {
		return false, fmt.Errorf("rs: want %d shards, got %d", c.k+c.m, len(shards))
	}
	n := len(shards[0])
	tmp := make([]byte, n)
	for i := 0; i < c.m; i++ {
		clear(tmp)
		for j := 0; j < c.k; j++ {
			if len(shards[j]) != n {
				return false, ErrShardSize
			}
			gf256.MulSliceXor(c.gen[c.k+i][j], shards[j], tmp)
		}
		if string(tmp) != string(shards[c.k+i]) {
			return false, nil
		}
	}
	return true, nil
}

// Reconstruct rebuilds every nil shard in place. Present shards must all
// have the same length. With more than m nil shards it returns
// ErrTooFewShards and leaves shards untouched.
func (c *Codec) Reconstruct(shards [][]byte) error {
	return c.reconstruct(shards, false)
}

// ReconstructData rebuilds only the nil data shards; nil parity shards stay
// nil. Reads use it because they never need parity.
func (c *Codec) ReconstructData(shards [][]byte) error {
	return c.reconstruct(shards, true)
}

func (c *Codec) reconstruct(shards [][]byte, dataOnly bool) error {
	if len(shards) != c.k+c.m {
		return fmt.Errorf("rs: want %d shards, got %d", c.k+c.m, len(shards))
	}
	size := -1
	present := 0
	for _, s := range shards {
		if s == nil {
			continue
		}
		if size >= 0 && len(s) != size {
			return ErrShardSize
		}
		size = len(s)
		present++
	}
	if present < c.k {
		return ErrTooFewShards
	}
	if present == c.k+c.m {
		return nil
	}
	// Choose the first k present shards; data shards come first, so with
	// no lost data shards the decode matrix is the identity and is skipped.
	rows := make([]int, 0, c.k)
	for i := 0; i < c.k+c.m && len(rows) < c.k; i++ {
		if shards[i] != nil {
			rows = append(rows, i)
		}
	}
	missingData := false
	for i := 0; i < c.k; i++ {
		if shards[i] == nil {
			missingData = true
		}
	}
	if missingData {
		dec, err := c.decodeMatrix(rows)
		if err != nil {
			return err
		}
		// dec maps the k chosen shards to the k data shards.
		for i := 0; i < c.k; i++ {
			if shards[i] != nil {
				continue
			}
			out := make([]byte, size)
			for j, r := range rows {
				gf256.MulSliceXor(dec[i][j], shards[r], out)
			}
			shards[i] = out
		}
	}
	if dataOnly {
		return nil
	}
	for i := c.k; i < c.k+c.m; i++ {
		if shards[i] != nil {
			continue
		}
		out := make([]byte, size)
		for j := 0; j < c.k; j++ {
			gf256.MulSliceXor(c.gen[i][j], shards[j], out)
		}
		shards[i] = out
	}
	return nil
}

func (c *Codec) decodeMatrix(rows []int) (matrix, error) {
	key := make([]byte, len(rows))
	for i, r := range rows {
		key[i] = byte(r)
	}
	c.mu.Lock()
	dec, ok := c.inverses[string(key)]
	c.mu.Unlock()
	if ok {
		return dec, nil
	}
	sub := newMatrix(c.k, c.k)
	for i, r := range rows {
		copy(sub[i], c.gen[r])
	}
	dec, err := invert(sub)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if len(c.inverses) > 4096 {
		clear(c.inverses)
	}
	c.inverses[string(key)] = dec
	c.mu.Unlock()
	return dec, nil
}
