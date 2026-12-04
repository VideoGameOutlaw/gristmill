package rs

import (
	"errors"

	"github.com/VideoGameOutlaw/gristmill/gf256"
)

// matrix is a dense row-major matrix over GF(256).
type matrix [][]byte

func newMatrix(rows, cols int) matrix {
	m := make(matrix, rows)
	buf := make([]byte, rows*cols)
	for i := range m {
		m[i] = buf[i*cols : (i+1)*cols : (i+1)*cols]
	}
	return m
}

var errSingular = errors.New("rs: matrix is singular")

// generator returns the (k+m) x k systematic encoding matrix: the identity
// on top of an m x k Cauchy matrix C[i][j] = 1 / (x_i + y_j) with
// x_i = k + i and y_j = j. Because the x's and y's are distinct elements,
// every square submatrix of a Cauchy matrix is invertible, and so is every
// k x k matrix made of rows of [I; C]: any k shards determine the data.
func generator(k, m int) matrix {
	g := newMatrix(k+m, k)
	for i := 0; i < k; i++ {
		g[i][i] = 1
	}
	for i := 0; i < m; i++ {
		for j := 0; j < k; j++ {
			g[k+i][j] = gf256.Inv(byte(k+i) ^ byte(j))
		}
	}
	return g
}

// invert returns the inverse of the square matrix a by Gauss-Jordan
// elimination on [a | I]. a is not modified.
func invert(a matrix) (matrix, error) {
	n := len(a)
	w := newMatrix(n, 2*n)
	for i := 0; i < n; i++ {
		copy(w[i], a[i])
		w[i][n+i] = 1
	}
	for col := 0; col < n; col++ {
		pivot := -1
		for r := col; r < n; r++ {
			if w[r][col] != 0 {
				pivot = r
				break
			}
		}
		if pivot < 0 {
			return nil, errSingular
		}
		w[col], w[pivot] = w[pivot], w[col]
		if c := w[col][col]; c != 1 {
			inv := gf256.Inv(c)
			for j := range w[col] {
				w[col][j] = gf256.Mul(w[col][j], inv)
			}
		}
		for r := 0; r < n; r++ {
			if r != col && w[r][col] != 0 {
				gf256.MulSliceXor(w[r][col], w[col], w[r])
			}
		}
	}
	out := newMatrix(n, n)
	for i := range out {
		copy(out[i], w[i][n:])
	}
	return out, nil
}
