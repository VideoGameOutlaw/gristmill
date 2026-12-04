#!/bin/sh
# Planted bugs: each mutation breaks one rule in a scratch copy of the
# source; the named packages' tests must then fail. Prints a table and exits
# non-zero if any mutant survives or does not apply. Every mutant is caught
# by a deterministic test (fixed seeds, no timing).
set -eu
cd "$(dirname "$0")/.."
root=$(pwd)
work="${TMPDIR:-/tmp}/gristmill-mutants.$$"
trap 'rm -rf "$work"' EXIT
survived=0
fresh() {
  rm -rf "$work"; mkdir -p "$work"
  cp -R "$root/go.mod" "$root/gf256" "$root/rs" "$root/internal" "$root/erasure" "$root/vfs" "$root/placement" "$root/store" "$root/s3" "$work/"
}
run() { # packages, description
  if (cd "$work" && go test -short -count=1 $1 >/dev/null 2>&1); then
    echo "SURVIVED     $2"; survived=1
  else
    echo "killed       $2"
  fi
}
mutate() { # file, perl expression, packages, description
  fresh
  perl -0pe "$2" "$root/$1" > "$work/$1"
  if cmp -s "$root/$1" "$work/$1"; then echo "NOT APPLIED  $4"; survived=1; return; fi
  run "$3" "$4"
}

mutate gf256/gf.go 's/expTable\[i\] = expTable\[i-255\]/expTable[i] = expTable[i-254]/' "./gf256 ./rs" "GF(256) exponent table off by one"
mutate rs/rs.go 's/gf256.MulSliceXor\(dec\[i\]\[j\], shards\[r\], out\)/gf256.MulSliceXor(dec[i][j], shards[j], out)/' ./rs "reconstruction reads shard by position, not by its index"
mutate s3/sigv4.go 's/\tsort.Slice\(pairs, func\(i, j int\) bool \{\n.*?\n\t\}\)\n//s' ./s3 "SigV4 canonical query not sorted"
mutate store/heal.go 's/dec, p.Size, deep\)/dec, p.Size, false)/' ./store "healing skips bit-rot checks (shallow even when deep)"
mutate store/store.go 's/return min\(s.k\+1, s.k\+s.m\)/return s.k/' ./store "write quorum k instead of k+1"
mutate erasure/erasure.go 's/if binary.LittleEndian.Uint32\(frame\) != Checksum\(frame\[4:\]\) \{/if false \&\& binary.LittleEndian.Uint32(frame) != Checksum(frame[4:]) {/' "./erasure ./store" "shard checksums not verified on read"

# Multipart ETag computed as the MD5 of the whole object instead of the MD5
# of the parts' MD5s: the mutant reads the parts back to hash them.
fresh
perl -0pe 's/ETag: MultipartETag\(sums\),/ETag: s.wholeMD5(id, dist, metaParts),/' "$root/store/multipart.go" > "$work/store/multipart.go"
cat > "$work/store/mutant_whole_md5.go" <<'GO'
package store

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"

	"github.com/VideoGameOutlaw/gristmill/erasure"
)

func (s *Store) wholeMD5(id string, dist []int, parts []Part) string {
	h := md5.New()
	dec, _ := erasure.NewDecoder(erasure.Layout{K: s.k, M: s.m, BlockSize: s.blockSize})
	for _, p := range parts {
		rs := make([]io.ReaderAt, len(dist))
		for i, d := range dist {
			if r, err := s.drives[d].Open(fmt.Sprintf("%s/%s/part.%d", mpDir, id, p.Number)); err == nil {
				rs[i] = r
			}
		}
		dec.ReadRange(rs, p.Size, 0, p.Size, h)
	}
	return hex.EncodeToString(h.Sum(nil))
}
GO
run "./store ./s3" "multipart ETag is the MD5 of the whole object"
exit $survived
