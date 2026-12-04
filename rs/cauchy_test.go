package rs

import "testing"

// The Cauchy entries are 1/(x_i + y_j) with x_i = k+i and y_j = j. For every
// shape with k+m <= 256 the x's and y's are distinct bytes and never equal
// each other, so no denominator is zero. The generator for k and a smaller
// m is the first rows of the one for 256-k, so checking m = 256-k for every
// k covers every shape.
func TestCauchyValidForAllShapes(t *testing.T) {
	for k := 1; k < 256; k++ {
		m := 256 - k
		g := generator(k, m)
		for i := 0; i < m; i++ {
			for j := 0; j < k; j++ {
				if x, y := k+i, j; x > 255 || x == y || g[k+i][j] == 0 {
					t.Fatalf("%d+%d: entry (%d,%d) x=%d y=%d value %d", k, m, i, j, x, y, g[k+i][j])
				}
			}
		}
		if k%37 == 0 || k == 1 || k == 255 {
			// Distinct x's give distinct rows in each column, as a Cauchy
			// matrix must.
			for j := 0; j < k; j++ {
				seen := map[byte]bool{}
				for i := 0; i < m; i++ {
					if seen[g[k+i][j]] {
						t.Fatalf("%d+%d: column %d repeats", k, m, j)
					}
					seen[g[k+i][j]] = true
				}
			}
		}
	}
}
