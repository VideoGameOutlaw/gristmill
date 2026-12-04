# Gristmill design

## Layers

| Package | Job |
| --- | --- |
| `gf256` | Arithmetic in GF(2^8): log/exp tables, a 256x256 product table, slice kernels. |
| `rs` | Systematic Reed-Solomon codec: Cauchy generator matrix, Gauss-Jordan inverse, encode and reconstruct. |
| `internal/refrs` | A slow textbook codec used only as a test oracle. It shares no code with `rs`. |
| `erasure` | Streams an object through the codec in stripes and frames each shard block with a CRC-32C. |
| `vfs` | The file operations a drive offers; a directory implementation and an in-memory one with fault injection. |
| `placement` | Consistent-hash ring that picks the k+m drives of an object. |
| `store` | Objects, metadata, write quorum, read selection, multipart uploads, healing and scrubbing. |
| `s3` | HTTP handler for the S3 subset and the SigV4 verifier. |

## Reed-Solomon over GF(256)

**The field.** Bytes are polynomials over GF(2) of degree below 8, reduced modulo
p(x) = x^8 + x^4 + x^3 + x^2 + 1 (0x11d). Addition is XOR. The element 2 (the
polynomial x) generates the multiplicative group of 255 elements, so every
non-zero a is 2^log(a). The tables are built by repeated doubling with a
conditional XOR of 0x11d; multiplication is exp[log a + log b] with the exp
table doubled to 510 entries so no modulo is needed, and the inverse is
exp[255 - log a]. `gf256` checks every one of the 65,536 products against
shift-and-add multiplication.

**The code.** With k data shards d_0..d_{k-1} (equal-length byte strings) the
encoder computes m parity shards

    p_i = sum_j C[i][j] * d_j        (sum is XOR, product is GF multiply, bytewise)

with the Cauchy matrix C[i][j] = 1 / (x_i + y_j), x_i = k + i, y_j = j. The full
generator is G = [I_k ; C], (k+m) x k, so shard r is row r of G times the data
vector. Every square submatrix of a Cauchy matrix is non-singular when the x's
are distinct, the y's are distinct and no x equals a y, and from that every
k x k matrix formed from k rows of [I ; C] is non-singular too (expand along
the identity rows). So any k shards determine the data, and the code is MDS:
it tolerates any m erasures, which is the most possible with m parity shards.
k + m is limited to 256 because x and y must be distinct field elements.

**Reconstruction.** Take the first k present shards, in index order, and the
matching rows of G as a k x k matrix A. A times the data vector equals the
present shards, so the data is A^-1 times them. A^-1 is computed by
Gauss-Jordan elimination on [A | I] (row swaps for a zero pivot, scale the
pivot row by the pivot's inverse, eliminate the column from every other row)
and cached per set of surviving rows. Lost parity is then re-encoded from the
data. Reads only need data, so `ReconstructData` skips that. If no data shard
is missing, no matrix is inverted at all: the code is systematic.

**Kernels.** The inner loop is `out[i] ^= T_c[in[i]]` with T_c the 256-byte
row of products by c, unrolled by eight. There is no SIMD; see the measured
numbers in the README.

**Oracle.** `internal/refrs` multiplies by shift-and-add, inverts by computing
a^254, encodes with a plain triple loop and decodes by solving the k x k
system from scratch for every byte position. The property test draws random
shapes (including 200+ data shards with 16 parity), random data and random
erasure patterns of up to m shards; parity must equal the oracle's byte for
byte and reconstruction must return the original shards. Every pattern of up
to m erasures is tried exhaustively for 4+2, 3+3, 6+3 and 5+4. More than m
erasures must fail with `ErrTooFewShards` and leave the input untouched.

## Stripes and bit rot

An object (or each multipart part) is cut into blocks of `BlockSize` bytes,
1 MiB by default. Each block is split into k data shards of ceil(len/k)
bytes, zero padded, and m parity shards are computed. Shard file i contains,
for each block in order:

    crc32c(shard block) : 4 bytes, little endian
    shard block         : ceil(len/k) bytes

All shard files of an object have the same length, which is a function of the
object size, k and the block size alone, so a reader can seek to block b at
b * (4 + ceil(BlockSize/k)) and the healer can spot a truncated file without
reading it. A read tries data shards first and parity after; a shard whose
block fails its checksum is set aside for the rest of the read and another is
used. Fewer than k intact shards for any block fails the read with a quorum
error. A torn write or a flipped bit therefore becomes an erasure, never wrong
data, as long as CRC-32C catches it (it catches every burst of up to 32 bits
and all single-bit errors).

## On-disk layout

Each drive is a directory:

    <bucket>/<escaped key>/xl.meta
    <bucket>/<escaped key>/xl.meta.prev            only while a write commits
    <bucket>/<escaped key>/<data dir id>/part.<n>
    .gristmill/tmp/<id>/...                    writes in progress
    .gristmill/multipart/<upload id>/upload.json, part.<n>, part.<n>.json

The key becomes a single directory name: bytes outside `[a-z0-9-_.~]`, and
a leading dot, are written as `%XX`. Upper-case letters are escaped too,
because the default file systems of macOS and Windows ignore case and `Map`
and `map` must not share a directory. The name never contains `/` or NUL and
never starts with a dot, so no key (`../x`, `/etc/passwd`, `a\..\b`) can
reach outside its bucket directory; a test stores such keys on real
directories and walks the tree afterwards. Escaped names longer than 255
bytes are refused, so keys are shorter than S3's 1,024-byte limit.

## xl.meta

Little-endian binary. Strings are a 16-bit length and bytes.

| Field | Size | Notes |
| --- | --- | --- |
| magic | 4 | `GMXL` |
| format version | 2 | 1 |
| flags | 2 | bit 0: delete marker; other bits must be zero |
| version id | 16 | random |
| mod time | 8 | Unix nanoseconds; the store makes these strictly increasing |
| size | 8 | object bytes |
| ETag | string | hex MD5, or hex MD5 of part MD5s + `-N` |
| content type | string | |
| user metadata | 2 + pairs | sorted by name, each name and value a string |
| k, m | 2 + 2 | |
| block size | 4 | at most 1 GiB |
| index | 2 | which shard this drive holds |
| distribution | 2 per shard | drive index of shard i |
| data dir | 16 | directory holding the part files |
| parts | 2 + per part | number (4), size (8), ETag (string) |
| checksum | 4 | CRC-32C of everything above |

The decoder checks the checksum first and bounds every count and length, so a
damaged file is reported as corrupt rather than misread. A fuzz target checks
that whatever it accepts re-encodes to the same bytes. Every copy of a version
is identical except for `index`.

## Writes and the write quorum

A PUT writes every shard file and a copy of xl.meta into `.gristmill/tmp/<id>`
on each of the object's k+m drives while hashing the body (MD5 for the ETag,
SHA-256 when the client signed the payload hash). The drives are written
concurrently, each by its own goroutine, and every file is synced. If the
Content-MD5 or signed SHA-256 does not match, or fewer than the write quorum
of drives got this far, the temporary directories are removed and nothing
changed. Otherwise every drive commits, all at once:

1. the staged data directory is synced and renamed into the object directory
   under a fresh name (nothing refers to it yet);
2. the current xl.meta, if any, is renamed to `xl.meta.prev`;
3. the object directory is synced, the staged xl.meta is renamed to
   `xl.meta`, and the object directory is synced again (and its parent, for a
   new object).

Only after the write quorum has committed does each drive delete
`xl.meta.prev` and the old data directory. Readers count a version on a drive
if it is that drive's `xl.meta` or `xl.meta.prev`. So xl.meta never names a
data directory that is incomplete on its drive, and a process that dies at
any point of the commit leaves every drive with the old version (current or
previous) or the new one: the old version keeps all its copies until the new
one has k+1. A test stops the store after each of the 109 file-system changes
of an overwrite (61 of a delete, 235 of a multipart upload and completion),
restarts it on the same in-memory drives, and requires the key to read as
the old or the new value, never an error, and to be fully redundant after a
deep heal. The in-memory drives do not model lost unsynced data; the sync
order above is argued, not tested.

If fewer than the write quorum commit, the drives that did commit rename
`xl.meta.prev` back (or remove the new xl.meta), so the failed write does not
show up later unless that rollback fails too. Healing settles any remains.

Concurrency: the body is staged without any lock; only reading the current
metadata, choosing the mod time and committing happen under the object's
lock (one of 256 striped read-write locks), so a slow upload does not hold up
other keys. Two PUTs of the same key therefore commit one after the other,
and the one that commits last wins: it gets the later mod time and the other
one's files are removed. A DELETE racing a PUT is ordered the same way.
`If-None-Match: *` is checked before the body is read and again under the
lock at commit.

Version order is mod time, then version id. A new version's mod time is the
later of the clock and one nanosecond after the newest version found on the
drives, so an overwrite wins even if the clock was set back. That matters when
m > k: on 2+4 an overwrite with three drives offline reaches the write quorum
of three while the three stale drives still hold k copies of the old version.

On a directory drive, `Sync` is `fsync` on Linux and `F_FULLFSYNC` (which
also flushes the drive's cache) on macOS, for files and directories alike.
File systems that cannot sync a directory (`EINVAL`, `ENOTSUP`) are let
through. Staging directories are created without syncs: they are cleared at
start-up, and their contents are synced before they move.

The write quorum is **k + 1** (k + m when m is 0). With fewer than k+1, two
acknowledged writes could land on disjoint sets of drives once k <= m, and a
version on exactly k drives is lost to one more failure before healing runs.

Deletes write a delete marker the same way. Healing removes the object
directory once every placement drive holds the marker.

## Reads: choosing a version

A read loads xl.meta from the k+m placement drives. A drive that does not
answer, or whose xl.meta fails to decode, is *silent*. Versions are ordered by
mod time, then version id, and tried newest first:

1. held by at least k drives: serve it (a delete marker means NoSuchKey);
2. held by c < k drives but c + silent >= k: fail with a quorum error, because
   the silent drives might hold the copies that make it the latest
   acknowledged write;
3. otherwise skip it: it can never have been acknowledged.

If nothing is chosen, the read fails with a quorum error when at least k+1
drives are silent, or when copies of some version other than a delete marker
remain: an object with more than m of its copies gone is damaged, not absent,
so GET and HEAD answer 503 rather than 404. Only when nothing but delete
markers (or nothing at all) is left is the object missing. Rule 3 assumes the
fault budget below holds; with more damage than that, an acknowledged version
can fall under k copies and rule 3 would fall back to an older one.

A listing walks the key names found on any drive and reads each one's
metadata. A key that cannot be decided because drives are silent fails the
whole listing with 503; a damaged key that every drive answered for is left
out and counted in the `X-Gristmill-Unreadable-Keys` response header (S3's
XML has no place for it).

## Fault budget and what the tests prove

The model-based test runs random PUT, GET, DELETE and heal operations against
the store and a map. Faults come in epochs: at most m drives are made faulty
per epoch, each with one of offline, replaced by an empty drive, out of space
after a few hundred bytes, torn writes (half of every buffer silently lost), or
silent bit flips, plus further bit flips and returns from offline on drives
already faulty. Healthy drives therefore hold every acknowledged version
intact, and the test demands that **every** read returns exactly the last
acknowledged value: an error fails the test as much as wrong data does. A
failed write may or may not have happened; the model keeps both outcomes until
a read decides. At the end of each epoch all drives are repaired, a deep heal
runs, every object is read, an independent checker (which does not use the
store's healing code) verifies that every placement drive has the same version
of xl.meta and shard files passing every checksum, and then m random drives
are taken offline and everything is read again.

## Healing and scrubbing

`HealObject` reads all placement drives' metadata, chooses the version as a
read would, and classifies each reachable drive: a source if it holds that
version (as xl.meta or xl.meta.prev) and every part file has the right length
(shallow) or passes every block checksum (deep); healthy if it is a source
whose xl.meta is that version. Sources that are not healthy (a commit stopped
half way) get a fresh xl.meta. For the others it rebuilds the missing shards
with `erasure.Rebuild` from the sources, writes them and a fresh xl.meta to a
temporary directory and commits them like a PUT. Stray data directories and
`xl.meta.prev` are deleted from healthy drives. If only delete markers are
left and every drive answered, the object directory is deleted. A damaged
object (copies left, fewer than k) is reported as a failure and left alone:
deleting it would destroy the last trace of data an operator might still
recover, and a DELETE or PUT of the key replaces it. `HealAll` also recreates
missing bucket directories of buckets that still exist. The scrubber is
`HealAll(deep)` on a timer.

Buckets: object writes hold a store-wide lock shared, and bucket creation and
deletion hold it exclusively, so a PUT in flight cannot recreate the
directory of a bucket being deleted (the deletion waits and then finds the
bucket not empty). Deleting a bucket needs every drive to answer: a drive
that is offline during the deletion would keep the directory and vote the
bucket back when it returns. A bucket holding a damaged object is not empty.

## Multipart uploads

Parts are erasure coded on the object's placement drives under
`.gristmill/multipart/<upload id>/`, each with a JSON sidecar giving its size
and MD5. Completing checks that part numbers ascend, that each listed part
exists on k drives with the given ETag, and that every part but the last has
at least 5 MiB. Drives holding every part then commit a new data directory
made by renaming the part files, with no copying; drives missing a part are
left to healing. If the completion does not reach the write quorum, the new
xl.meta is rolled back and the part files are renamed back into the upload,
so the client can complete it again. Abort takes the object's lock, so it
cannot pull the parts out from under a completion in progress.

Reading an object of more than 32 parts opens each part's shard files when
the read reaches that part instead of all at once (10,000 parts would need
60,000 open files on 4+2). Such a read can fail if the object is overwritten
while it runs; objects of up to 32 parts keep the files they opened and are
not affected. The ETag is the MD5 of the concatenated binary MD5s of the
parts followed by `-` and the part count.

## Signature Version 4

The verifier rebuilds the canonical request (method, URI-encoded path,
query pairs decoded, re-encoded and sorted by name then value, the signed
headers lower-cased with values trimmed and inner spaces collapsed, the
signed header list, the payload hash), hashes it into the string to sign under
the credential scope `date/region/s3/aws4_request`, derives the signing key by
the HMAC chain `"AWS4"+secret -> date -> region -> service -> "aws4_request"`
and compares signatures in constant time. Requests more than 15 minutes from
the server clock are refused; presigned URLs are valid from 15 minutes before
X-Amz-Date to X-Amz-Expires after it (at most 7 days). Canonicalising the
headers works on copies, so a signed `x-amz-meta-*` value is stored as sent.
The path is the decoded path encoded once, as S3 does (other AWS services
encode it twice). Every `x-amz-*` header in a header-signed request must be
in the signed list, as S3 requires; otherwise anyone on the path could add
metadata to a signed PUT. When the client signs a hex payload hash, the body
is hashed while it is stored (PUT and UploadPart) or read (the
CompleteMultipartUpload XML) and the request is refused on mismatch;
`UNSIGNED-PAYLOAD` skips that. Streaming payloads are described below; those
signed with SigV4a (ECDSA) are not supported. PUT and UploadPart bodies are limited to 5 GiB even without a
Content-Length, and the CompleteMultipartUpload body to 1 MiB and 10,000
parts; Go's XML decoder expands no custom entities and limits nesting. The tests check the AWS documentation examples: the signing-key
derivation example, the `get-vanilla` test-suite case, the four S3
Authorization-header examples (GET object with a range, PUT object, GET
?lifecycle, GET bucket list) and the S3 presigned-URL example.

## Streaming (aws-chunked) uploads

With `x-amz-content-sha256` set to one of the streaming values the body is
`aws-chunked`: `<hex size>[;chunk-signature=<sig>]\r\n<data>\r\n` repeated,
a final chunk of size 0, then (trailer variants) trailing headers and an
empty line. `x-amz-decoded-content-length` gives the object size; it must be
present and is what the size limit applies to.

- `STREAMING-AWS4-HMAC-SHA256-PAYLOAD`: every chunk, including the final
  empty one, carries a signature; chunk i's string to sign is
  `AWS4-HMAC-SHA256-PAYLOAD`, the date, the scope, the previous signature
  (the Authorization header's for the first chunk), the SHA-256 of the empty
  string and the SHA-256 of the chunk.
- `STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER`: the same, followed by the
  checksum named in `x-amz-trailer` and `x-amz-trailer-signature`, signed over
  `AWS4-HMAC-SHA256-TRAILER`, date, scope, the last chunk signature and the
  SHA-256 of the trailing headers as `name:value\n` lines.
- `STREAMING-UNSIGNED-PAYLOAD-TRAILER`: unsigned chunks and an unsigned
  trailing checksum.

The decoder is a reader between the request and the store. It hashes each
chunk as it passes and checks the signature at the chunk's end, so data
reaches the staging files before its chunk is verified; any failure (bad
signature, bad framing, truncation, more or fewer bytes than declared, wrong
checksum) is a read error, which abandons the write before anything is
committed. Chunks other than the last data chunk must be at least 8 KiB, as
in S3, which bounds the framing overhead; no chunk may declare more than
64 MiB, and header and trailer lines are limited to 4 KiB. A checksum in an
`x-amz-checksum-*` header on a plain body is checked the same way.
Content-MD5, `If-None-Match: *` and the 5 GiB limit work on the decoded
bytes.
