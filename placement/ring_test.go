package placement

import (
	"fmt"
	"testing"
)

func ids(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("drive-%d", i)
	}
	return out
}

func TestPlaceIsDistinctAndStable(t *testing.T) {
	r, _ := New(ids(8))
	r2, _ := New(ids(8))
	for i := 0; i < 1000; i++ {
		name := fmt.Sprintf("bucket/object-%d", i)
		p, err := r.Place(name, 6)
		if err != nil {
			t.Fatal(err)
		}
		q, _ := r2.Place(name, 6)
		seen := map[int]bool{}
		for j, d := range p {
			if seen[d] || d < 0 || d >= 8 || q[j] != d {
				t.Fatalf("%s: %v %v", name, p, q)
			}
			seen[d] = true
		}
	}
	if _, err := r.Place("x", 9); err == nil {
		t.Fatal("placed 9 shards on 8 drives")
	}
}

// Each drive should get roughly its share of first shards, and adding a
// ninth drive should move only about a ninth of first placements.
func TestBalanceAndMovement(t *testing.T) {
	r8, _ := New(ids(8))
	r9, _ := New(ids(9))
	const n = 20000
	count := make([]int, 8)
	moved := 0
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("b/k%d", i)
		a, _ := r8.Place(name, 1)
		b, _ := r9.Place(name, 1)
		count[a[0]]++
		if a[0] != b[0] {
			if b[0] != 8 {
				t.Fatalf("%s moved between old drives %d -> %d", name, a[0], b[0])
			}
			moved++
		}
	}
	for d, c := range count {
		if c < n/8*6/10 || c > n/8*14/10 {
			t.Errorf("drive %d got %d of %d", d, c, n)
		}
	}
	if moved < n/9/2 || moved > n/9*2 {
		t.Errorf("moved %d of %d", moved, n)
	}
}
