// Package refrs is a slow textbook Reed-Solomon code used only as a test
// oracle. It shares no code with package rs or gf256: multiplication is
// shift-and-add, inversion is a^254 by repeated multiplication, encoding is
// a plain matrix-vector product per byte, and decoding solves the k x k
// linear system per byte position by Gaussian elimination.
package refrs

import "errors"

const poly = 0x11d

// Mul is carry-less multiplication modulo the field polynomial.
func Mul(a, b byte) byte {
	var p byte
	for b != 0 {
		if b&1 != 0 {
			p ^= a
		}
		hi := a & 0x80
		a <<= 1
		if hi != 0 {
			a ^= poly & 0xff
		}
		b >>= 1
	}
	return p
}

// Inv returns a^254, the inverse of a non-zero a (a^255 = 1).
func Inv(a byte) byte {
	r := byte(1)
	for i := 0; i < 254; i++ {
		r = Mul(r, a)
	}
	return r
}

// Generator row i of the systematic Cauchy code.
func row(k, i int) []byte {
	r := make([]byte, k)
	if i < k {
		r[i] = 1
		return r
	}
	for j := 0; j < k; j++ {
		r[j] = Inv(byte(i) ^ byte(j))
	}
	return r
}

// Encode returns k+m shards for the k data shards.
func Encode(data [][]byte, m int) [][]byte {
	k := len(data)
	n := len(data[0])
	out := make([][]byte, k+m)
	for i := 0; i < k+m; i++ {
		r := row(k, i)
		out[i] = make([]byte, n)
		for b := 0; b < n; b++ {
			var s byte
			for j := 0; j < k; j++ {
				s ^= Mul(r[j], data[j][b])
			}
			out[i][b] = s
		}
	}
	return out
}

// Decode recovers the k data shards from any k present shards (nil marks a
// missing one).
func Decode(shards [][]byte, k int) ([][]byte, error) {
	var idx []int
	for i, s := range shards {
		if s != nil && len(idx) < k {
			idx = append(idx, i)
		}
	}
	if len(idx) < k {
		return nil, errors.New("refrs: too few shards")
	}
	n := len(shards[idx[0]])
	data := make([][]byte, k)
	for j := range data {
		data[j] = make([]byte, n)
	}
	for b := 0; b < n; b++ {
		// Augmented system A x = y, solved fresh for every byte.
		a := make([][]byte, k)
		for r, i := range idx {
			a[r] = append(row(k, i), shards[i][b])
		}
		for col := 0; col < k; col++ {
			p := col
			for a[p][col] == 0 {
				p++
			}
			a[col], a[p] = a[p], a[col]
			inv := Inv(a[col][col])
			for c := col; c <= k; c++ {
				a[col][c] = Mul(a[col][c], inv)
			}
			for r := 0; r < k; r++ {
				if r != col && a[r][col] != 0 {
					f := a[r][col]
					for c := col; c <= k; c++ {
						a[r][c] ^= Mul(f, a[col][c])
					}
				}
			}
		}
		for j := 0; j < k; j++ {
			data[j][b] = a[j][k]
		}
	}
	return data, nil
}
