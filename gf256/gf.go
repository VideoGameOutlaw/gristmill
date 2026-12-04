// Package gf256 implements arithmetic in the finite field GF(2^8) with the
// reducing polynomial x^8 + x^4 + x^3 + x^2 + 1 (0x11d) and generator 2.
//
// Addition is XOR. Multiplication uses logarithm and exponent tables built
// at start-up with integer shifts only, so the tables are identical on every
// platform.
package gf256

// Poly is the reducing polynomial, including the x^8 term.
const Poly = 0x11d

var (
	expTable [512]byte
	logTable [256]byte
	// mulTable[a][b] = a*b, used by the hot loops.
	mulTable [256][256]byte
	invTable [256]byte
)

func init() {
	x := 1
	for i := 0; i < 255; i++ {
		expTable[i] = byte(x)
		logTable[x] = byte(i)
		x <<= 1
		if x&0x100 != 0 {
			x ^= Poly
		}
	}
	// The exponent table is doubled so that log(a)+log(b) never needs a
	// modulo: the sum of two logs is at most 508.
	for i := 255; i < 512; i++ {
		expTable[i] = expTable[i-255]
	}
	for a := 1; a < 256; a++ {
		for b := 1; b < 256; b++ {
			mulTable[a][b] = expTable[int(logTable[a])+int(logTable[b])]
		}
		invTable[a] = expTable[255-int(logTable[a])]
	}
}

// Add returns a + b, which in characteristic 2 is also a - b.
func Add(a, b byte) byte { return a ^ b }

// Mul returns a * b.
func Mul(a, b byte) byte { return mulTable[a][b] }

// Inv returns the multiplicative inverse of a. Inv(0) panics.
func Inv(a byte) byte {
	if a == 0 {
		panic("gf256: inverse of zero")
	}
	return invTable[a]
}

// Div returns a / b. Div by zero panics.
func Div(a, b byte) byte { return Mul(a, Inv(b)) }

// Exp returns 2^n for n >= 0.
func Exp(n int) byte { return expTable[n%255] }

// MulTable returns the 256-entry row of products c*x for all x. The hot
// encode loop indexes it with the input byte.
func MulTable(c byte) *[256]byte { return &mulTable[c] }

// MulSliceXor sets out[i] ^= c * in[i] for every i. len(out) must be at
// least len(in).
func MulSliceXor(c byte, in, out []byte) {
	if c == 0 {
		return
	}
	out = out[:len(in)]
	if c == 1 {
		for i, v := range in {
			out[i] ^= v
		}
		return
	}
	t := &mulTable[c]
	n := len(in) &^ 7
	for i := 0; i < n; i += 8 {
		o := out[i : i+8 : i+8]
		s := in[i : i+8 : i+8]
		o[0] ^= t[s[0]]
		o[1] ^= t[s[1]]
		o[2] ^= t[s[2]]
		o[3] ^= t[s[3]]
		o[4] ^= t[s[4]]
		o[5] ^= t[s[5]]
		o[6] ^= t[s[6]]
		o[7] ^= t[s[7]]
	}
	for i := n; i < len(in); i++ {
		out[i] ^= t[in[i]]
	}
}

// MulSlice sets out[i] = c * in[i].
func MulSlice(c byte, in, out []byte) {
	t := &mulTable[c]
	out = out[:len(in)]
	for i, v := range in {
		out[i] = t[v]
	}
}
