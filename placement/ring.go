// Package placement maps object names to drives with a consistent-hash
// ring. Each drive owns VNodes points on a 64-bit ring; an object's shards
// go to the first k+m distinct drives found walking clockwise from the hash
// of its name. Adding a drive moves only the shards whose walk now meets
// the new drive first.
package placement

import (
	"fmt"
	"hash/fnv"
	"sort"
	"strconv"
)

// VNodes is the number of ring points per drive.
const VNodes = 64

type point struct {
	h     uint64
	drive int
}

// Ring is an immutable consistent-hash ring.
type Ring struct {
	ids    []string
	points []point
}

// Hash is 64-bit FNV-1a followed by a SplitMix64 finaliser, which spreads
// the nearby inputs FNV produces for "drive#1", "drive#2"... over the ring.
func Hash(s string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(s))
	x := h.Sum64()
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return x
}

// New builds a ring over drive ids, which must be distinct.
func New(ids []string) (*Ring, error) {
	r := &Ring{ids: append([]string(nil), ids...)}
	seen := map[string]bool{}
	for i, id := range ids {
		if seen[id] {
			return nil, fmt.Errorf("placement: duplicate drive id %q", id)
		}
		seen[id] = true
		for v := 0; v < VNodes; v++ {
			r.points = append(r.points, point{Hash(id + "#" + strconv.Itoa(v)), i})
		}
	}
	sort.Slice(r.points, func(a, b int) bool {
		if r.points[a].h != r.points[b].h {
			return r.points[a].h < r.points[b].h
		}
		return r.points[a].drive < r.points[b].drive
	})
	return r, nil
}

// Drives returns the number of drives.
func (r *Ring) Drives() int { return len(r.ids) }

// Place returns n distinct drive indices for name; element i holds shard i.
func (r *Ring) Place(name string, n int) ([]int, error) {
	if n > len(r.ids) {
		return nil, fmt.Errorf("placement: %d shards need %d drives, have %d", n, n, len(r.ids))
	}
	h := Hash(name)
	start := sort.Search(len(r.points), func(i int) bool { return r.points[i].h >= h })
	out := make([]int, 0, n)
	used := make([]bool, len(r.ids))
	for i := 0; len(out) < n; i++ {
		p := r.points[(start+i)%len(r.points)]
		if !used[p.drive] {
			used[p.drive] = true
			out = append(out, p.drive)
		}
	}
	return out, nil
}

// Points returns every ring point's hash and drive, in ring order.
func (r *Ring) Points() (hashes []uint64, drives []int) {
	for _, p := range r.points {
		hashes = append(hashes, p.h)
		drives = append(drives, p.drive)
	}
	return hashes, drives
}
