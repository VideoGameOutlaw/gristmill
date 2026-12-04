package gf256

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

// The tables are built at start-up with integer shifts only. Their hash is
// pinned to a value computed independently (a separate script doing
// shift-and-add multiplication and brute-force inverses), so a build on any
// platform that produced different tables, and so incompatible shard
// files, fails here.
func TestTablesArePinned(t *testing.T) {
	h := sha256.New()
	h.Write(expTable[:])
	h.Write(logTable[:])
	h.Write(invTable[:])
	for a := range mulTable {
		h.Write(mulTable[a][:])
	}
	const want = "2c59579cf9eea2e29679af562e844f417e50c312fec241d43afe8ea80770dd48"
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		t.Fatalf("GF(256) tables hash %s, want %s", got, want)
	}
}
