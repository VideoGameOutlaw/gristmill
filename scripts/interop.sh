#!/bin/sh
# Talks to a real gristmill server on 127.0.0.1 with clients that have
# their own SigV4 signers: curl --aws-sigv4 always, and the aws CLI or
# rclone if they happen to be installed (they are never installed here).
# The keys are made up for this run.
set -eu
cd "$(dirname "$0")/.."
work="${TMPDIR:-/tmp}/gristmill-interop.$$"
mkdir -p "$work"
port="${GRISTMILL_INTEROP_PORT:-19431}"
base="http://127.0.0.1:$port"
export GRISTMILL_ACCESS_KEY=INTEROPACCESSKEY0001 GRISTMILL_SECRET_KEY=interop-secret-made-up-for-this-script
go build -o "$work/gristmill" ./cmd/gristmill
"$work/gristmill" serve -dir "$work/data" -listen "127.0.0.1:$port" -scrub 0 2>"$work/server.log" &
pid=$!
trap 'st=$?; kill $pid 2>/dev/null; wait $pid 2>/dev/null; rm -rf "$work"; exit $st' EXIT
for _ in 1 2 3 4 5 6 7 8 9 10; do curl -s -o /dev/null "$base/" && break; sleep 0.3; done
sig="aws:amz:us-east-1:s3"
user="$GRISTMILL_ACCESS_KEY:$GRISTMILL_SECRET_KEY"
fail() { echo "FAIL: $1"; cat "$work/server.log"; exit 1; }

head -c 300000 /dev/urandom > "$work/in.bin"
code=$(curl -s -o /dev/null -w '%{http_code}' --aws-sigv4 "$sig" --user "$user" -X PUT "$base/interop")
[ "$code" = 200 ] || fail "curl create bucket: $code"
code=$(curl -s -o /dev/null -w '%{http_code}' --aws-sigv4 "$sig" --user "$user" -T "$work/in.bin" "$base/interop/dir/in.bin")
[ "$code" = 200 ] || fail "curl PUT: $code"
curl -sf --aws-sigv4 "$sig" --user "$user" -o "$work/out.bin" "$base/interop/dir/in.bin" || fail "curl GET"
cmp -s "$work/in.bin" "$work/out.bin" || fail "curl GET returned different bytes"
curl -sf --aws-sigv4 "$sig" --user "$user" -H 'Range: bytes=100-199' -o "$work/range.bin" "$base/interop/dir/in.bin" || fail "curl range GET"
dd if="$work/in.bin" of="$work/want.bin" bs=1 skip=100 count=100 2>/dev/null
cmp -s "$work/range.bin" "$work/want.bin" || fail "range GET differs"
curl -sf --aws-sigv4 "$sig" --user "$user" "$base/interop?list-type=2&prefix=dir/" | grep -q '<Key>dir/in.bin</Key>' || fail "curl list"
url=$("$work/gristmill" presign -expires 10m "$base/interop/dir/in.bin")
curl -sf -o "$work/pre.bin" "$url" || fail "presigned GET"
cmp -s "$work/in.bin" "$work/pre.bin" || fail "presigned GET differs"
code=$(curl -s -o /dev/null -w '%{http_code}' "$base/interop/dir/in.bin")
[ "$code" = 403 ] || fail "unsigned GET was not refused: $code"
# A key with characters that must be encoded in the canonical path, and
# user metadata that curl signs as an x-amz-* header.
odd='Mill%20Race%2B%C3%BCber%20%281%29.txt'
code=$(curl -s -o /dev/null -w '%{http_code}' --aws-sigv4 "$sig" --user "$user" -H 'x-amz-meta-note: two  spaces' -T "$work/range.bin" "$base/interop/$odd")
[ "$code" = 200 ] || fail "curl PUT of an encoded key with metadata: $code"
curl -sf --aws-sigv4 "$sig" --user "$user" -o "$work/odd.bin" -D "$work/odd.hdr" "$base/interop/$odd" || fail "curl GET of an encoded key"
cmp -s "$work/range.bin" "$work/odd.bin" || fail "encoded key returned different bytes"
grep -qi '^x-amz-meta-note: two  spaces' "$work/odd.hdr" || fail "metadata not stored as sent"
echo "curl --aws-sigv4: bucket, PUT, GET, range GET, list, presigned GET, unsigned refused, encoded key with metadata: ok"

if command -v aws >/dev/null 2>&1; then
  # The aws CLI signs with its own SigV4 code and, depending on version,
  # sends aws-chunked bodies (signed chunks, or unsigned chunks with a
  # trailing x-amz-checksum). A file over 8 MiB makes it use multipart.
  awsc() {
    AWS_ACCESS_KEY_ID=$GRISTMILL_ACCESS_KEY AWS_SECRET_ACCESS_KEY=$GRISTMILL_SECRET_KEY AWS_DEFAULT_REGION=us-east-1 \
      AWS_CONFIG_FILE=/dev/null AWS_SHARED_CREDENTIALS_FILE=/dev/null aws --endpoint-url "$base" "$@"
  }
  head -c 12000000 /dev/urandom > "$work/big.bin"
  awsc s3 cp "$work/in.bin" s3://interop/aws/small.bin >"$work/aws.log" 2>&1 || { cat "$work/aws.log"; fail "aws s3 cp up (small)"; }
  awsc s3 cp "$work/big.bin" s3://interop/aws/big.bin >"$work/aws.log" 2>&1 || { cat "$work/aws.log"; fail "aws s3 cp up (multipart)"; }
  awsc s3 cp s3://interop/aws/big.bin "$work/big.out" >"$work/aws.log" 2>&1 || { cat "$work/aws.log"; fail "aws s3 cp down"; }
  cmp -s "$work/big.bin" "$work/big.out" || fail "aws s3 cp round trip differs"
  awsc s3 cp s3://interop/aws/small.bin "$work/small.out" >"$work/aws.log" 2>&1 || { cat "$work/aws.log"; fail "aws s3 cp down (small)"; }
  cmp -s "$work/in.bin" "$work/small.out" || fail "aws s3 cp small round trip differs"
  awsc s3 ls s3://interop/aws/ >"$work/ls.txt" 2>&1 || { cat "$work/ls.txt"; fail "aws s3 ls"; }
  grep -q 'big.bin' "$work/ls.txt" && grep -q 'small.bin' "$work/ls.txt" || { cat "$work/ls.txt"; fail "aws s3 ls misses objects"; }
  awsc s3api put-object --bucket interop --key aws/crc.bin --body "$work/in.bin" --checksum-algorithm CRC32 >"$work/aws.log" 2>&1 || { cat "$work/aws.log"; fail "aws s3api put-object --checksum-algorithm CRC32"; }
  curl -sf --aws-sigv4 "$sig" --user "$user" -o "$work/crc.out" "$base/interop/aws/crc.bin" || fail "GET of the CRC32 upload"
  cmp -s "$work/in.bin" "$work/crc.out" || fail "CRC32 upload differs"
  echo "aws CLI ($(aws --version 2>&1 | cut -d' ' -f1)): s3 cp up and down (12 MB multipart and 300 KB), s3 ls, s3api put-object --checksum-algorithm CRC32: ok"
else
  echo "aws CLI not installed: skipped"
fi
if command -v rclone >/dev/null 2>&1; then
  RCLONE_CONFIG_GM_TYPE=s3 RCLONE_CONFIG_GM_PROVIDER=Other RCLONE_CONFIG_GM_ENDPOINT="$base" \
    RCLONE_CONFIG_GM_ACCESS_KEY_ID=$GRISTMILL_ACCESS_KEY RCLONE_CONFIG_GM_SECRET_ACCESS_KEY=$GRISTMILL_SECRET_KEY \
    rclone copyto "$work/in.bin" gm:interop/rclone.bin || fail "rclone copyto"
  echo "rclone: ok"
else
  echo "rclone not installed: skipped"
fi
trap - EXIT
kill $pid 2>/dev/null
wait $pid 2>/dev/null || true
rm -rf "$work"
exit 0
