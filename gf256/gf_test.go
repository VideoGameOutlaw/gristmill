package gf256

import "testing"

// slowMul is carry-less multiplication followed by reduction, bit by bit.
func slowMul(a, b byte) byte {
	var p uint16
	x, y := uint16(a), uint16(b)
	for y != 0 {
		if y&1 != 0 {
			p ^= x
		}
		x <<= 1
		if x&0x100 != 0 {
			x ^= Poly
		}
		y >>= 1
	}
	return byte(p)
}

func TestMulMatchesBitwise(t *testing.T) {
	for a := 0; a < 256; a++ {
		for b := 0; b < 256; b++ {
			if got, want := Mul(byte(a), byte(b)), slowMul(byte(a), byte(b)); got != want {
				t.Fatalf("%d*%d = %d, want %d", a, b, got, want)
			}
		}
	}
}

func TestKnownProducts(t *testing.T) {
	// Values for polynomial 0x11d, worked by hand: 2*0x80 = 0x100 ^ 0x11d = 0x1d.
	cases := []struct{ a, b, p byte }{
		{2, 0x80, 0x1d}, {3, 7, 9}, {0x53, 1, 0x53}, {0, 0xff, 0}, {0x80, 0x80, 0x13},
	}
	for _, c := range cases {
		if got := Mul(c.a, c.b); got != c.p {
			t.Errorf("%#x*%#x = %#x, want %#x", c.a, c.b, got, c.p)
		}
	}
}

func TestInverseAndGenerator(t *testing.T) {
	seen := map[byte]bool{}
	for n := 0; n < 255; n++ {
		seen[Exp(n)] = true
	}
	if len(seen) != 255 || seen[0] {
		t.Fatalf("2 does not generate the multiplicative group: %d elements", len(seen))
	}
	for a := 1; a < 256; a++ {
		if Mul(byte(a), Inv(byte(a))) != 1 {
			t.Fatalf("a*inv(a) != 1 for %d", a)
		}
		if Div(Mul(byte(a), 0x37), 0x37) != byte(a) {
			t.Fatalf("div does not undo mul for %d", a)
		}
	}
}

func TestSliceOps(t *testing.T) {
	in := make([]byte, 37)
	for i := range in {
		in[i] = byte(i*29 + 5)
	}
	for _, c := range []byte{0, 1, 2, 0x8e, 0xff} {
		out := make([]byte, len(in))
		for i := range out {
			out[i] = byte(i)
		}
		MulSliceXor(c, in, out)
		for i := range in {
			if out[i] != byte(i)^slowMul(c, in[i]) {
				t.Fatalf("MulSliceXor c=%d i=%d", c, i)
			}
		}
		MulSlice(c, in, out)
		for i := range in {
			if out[i] != slowMul(c, in[i]) {
				t.Fatalf("MulSlice c=%d i=%d", c, i)
			}
		}
	}
}
