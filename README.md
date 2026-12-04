# Gristmill

Gristmill is a single-node, S3-compatible object store in standard-library Go that splits every object into Reed-Solomon shards over GF(2^8), spreads them across drives by consistent hashing, checks every shard block for bit rot, and heals what is lost.

**[Open the live demo](https://videogameoutlaw.github.io/gristmill/)**

![The browser page: a water wheel, a millstone showing the placement ring, drives holding sacks of data and parity shards, the stripe map and the parity coefficients](docs/screenshot.png)

> Built by Claude Opus 5.5, published as an experiment.

It is for study. It runs on one machine, has one key pair and no IAM or bucket policies, and has never held data anyone cared about.

## Features

- **Reed-Solomon written from scratch.** GF(256) log/exp tables with polynomial 0x11d, a systematic Cauchy generator matrix, Gauss-Jordan inversion with a cache of decode matrices, any k data and m parity shards with k+m up to 256. Any m lost shards are rebuilt; more fail with an error.
- **Stripes with checksums.** Objects are encoded in 1 MiB stripes. Every shard block carries a CRC-32C, so a flipped bit or torn write becomes an erasure instead of wrong data.
- **Drives.** N directories on the host, or in-memory drives for tests that can run out of space, tear writes, flip bits, vanish, or come back empty.
- **Placement.** A consistent-hash ring with 64 points per drive picks the k+m drives of each object.
- **Crash-safe writes with a quorum.** Shards and metadata are staged on all drives at once, synced, and renamed into place in an order that leaves the old or the new version readable wherever the process stops; a write needs k+1 drives and is rolled back if it gets fewer. Each drive keeps its own copy of a checksummed binary `xl.meta`.
- **Healing and scrubbing.** A heal pass rebuilds missing, stale or corrupt shards and metadata; the scrubber runs a deep pass (every block checksum) on a timer.
- **S3 API subset.** PUT, GET, HEAD, DELETE object; create, delete, head and list buckets; ListObjectsV2 with prefix, delimiter, start-after, continuation tokens and `encoding-type=url`; multipart upload (initiate, upload part, complete, abort) with S3's ETag rule; single range GETs; If-Match, If-None-Match, If-Modified-Since, If-Unmodified-Since, and `If-None-Match: *` on PUT; Content-MD5 checks.
- **Signature Version 4.** Header and presigned-URL authentication written from the specification and checked against the examples in the AWS documentation. A signed payload hash is verified against the body before the write commits.
- **Streaming uploads.** `aws-chunked` bodies as current SDKs and the aws CLI send them: signed chunks (`STREAMING-AWS4-HMAC-SHA256-PAYLOAD`, checked against the AWS documentation's chunked-upload example), signed chunks with a signed trailer, and unsigned chunks with a trailing checksum. `x-amz-checksum-crc32`, `crc32c`, `crc64nvme`, `sha1` and `sha256`, in a header or a trailer, are verified against the body.
- **Browser page.** The real store compiled to WebAssembly on in-memory drives: choose k and m, store text or a small image, knock drives out, replace them, flip bits, read back and scrub.

## How it works

**Encoding.** A block is split into k equal data shards (zero padded). Parity shard i is the GF(256) sum over j of C[i][j] times data shard j, where C[i][j] = 1/(x_i + y_j) with x_i = k+i and y_j = j. Addition is XOR; multiplication is a lookup in a 256 x 256 product table built from logarithms of the generator 2. Because every square submatrix of a Cauchy matrix is invertible, any k rows of the generator [I; C] form an invertible matrix, so any k shards determine the block.

**Decoding.** The reader takes the first k shards whose block checksums hold, inverts the matching k x k rows of the generator by Gauss-Jordan elimination, and multiplies. When no data shard is missing there is nothing to invert: the code is systematic and the data shards are the data.

**Writes.** Every placement drive gets the shard file and an xl.meta copy in a temporary directory, written concurrently and synced. If the body's MD5 or signed SHA-256 does not match, or fewer than k+1 drives staged it, nothing is committed. Each drive then renames the data directory into place, moves the old xl.meta aside to `xl.meta.prev`, and renames the new xl.meta into place, syncing the directory in between. The old version's files are deleted only once k+1 drives have committed; with fewer, the commit is rolled back. A new version is stamped later than any version already on the drives, so a clock set back cannot make an overwrite lose.

**Reads.** The store reads xl.meta (and any `xl.meta.prev` of an interrupted write) from all placement drives and takes the newest version that k drives agree on. A newer version held by fewer than k drives makes the read fail if the silent drives could still hold k copies of it, and is skipped if they cannot; the read never falls back to older data that might hide an acknowledged write. An object with copies left but fewer than k is damaged, not missing: GET and HEAD answer 503, not 404.

**Healing.** For the chosen version, each drive's xl.meta and shard files are checked (length only, or every block checksum when deep). Bad or missing shards are rebuilt from k good ones and committed like a write. Delete markers are removed once every drive has one. A damaged object is reported and left alone.

The math, byte format of xl.meta, quorum rules and test design are in [docs/DESIGN.md](docs/DESIGN.md).

## Usage

```sh
go build -o gristmill ./cmd/gristmill
export GRISTMILL_ACCESS_KEY=MILLEREXAMPLEKEY0001 GRISTMILL_SECRET_KEY=made-up-secret-for-local-use
./gristmill serve -dir data -drives 6 -k 4 -m 2 -listen 127.0.0.1:9000
```

The server refuses to listen on anything but a loopback address. curl 7.75 and later can sign requests itself:

```sh
S="aws:amz:us-east-1:s3"; U="$GRISTMILL_ACCESS_KEY:$GRISTMILL_SECRET_KEY"
curl --aws-sigv4 "$S" --user "$U" -X PUT http://127.0.0.1:9000/granary
curl --aws-sigv4 "$S" --user "$U" -T harvest.txt http://127.0.0.1:9000/granary/2026/harvest.txt
curl --aws-sigv4 "$S" --user "$U" -H 'Range: bytes=0-99' http://127.0.0.1:9000/granary/2026/harvest.txt
curl --aws-sigv4 "$S" --user "$U" 'http://127.0.0.1:9000/granary?list-type=2&prefix=2026/&delimiter=/'

# A presigned URL needs no credentials on the client side:
curl "$(./gristmill presign -expires 15m http://127.0.0.1:9000/granary/2026/harvest.txt)"
```

Only path-style URLs (`http://host/bucket/key`) are understood. The page: `./scripts/build-web.sh`, then serve `web/dist` with any static file server.

## Measured numbers

From `./gristmill bench -dir <scratch> -mb 32` on a 2013 Mac Pro (Xeon E5-1680 v2, 3.0 GHz), macOS, GOMAXPROCS=3, while other work was running on the machine. These are single runs; expect noise.

| Codec, one goroutine, 1 MiB stripes | Encode | Reconstruct m lost data shards |
| --- | --- | --- |
| 4+2 | 701 MiB/s | 690 MiB/s |
| 8+4 | 357 MiB/s | 356 MiB/s |
| 12+4 | 373 MiB/s | 378 MiB/s |

| Store over loopback HTTP, 4+2 on 6 drive directories, 4 objects of 32 MiB | |
| --- | --- |
| PUT (unsigned payload) | 66 MiB/s |
| GET | 1,883 MiB/s |
| Heal after replacing one drive with an empty one | 4 shards (32 MiB) rebuilt in 0.53 s: about 17 s per GiB of rebuilt shard data |
| Deep scrub of the same 128 MiB afterwards | 46 ms |

The codec is plain Go table lookups without SIMD, so it is several times slower than libraries that use vector instructions. PUT is bound by syncing, not by the code: the six drive directories share one SSD, and on macOS every file and directory sync is `F_FULLFSYNC`, which flushes the whole drive cache, so syncs queue up on the device. Writing and syncing six 8 MiB files took about 165 ms whether done in parallel or one after another, and a 32 MiB PUT spends roughly 0.18 s of CPU (MD5, encoding, CRC) out of about 0.48 s. Writing the drives concurrently moved PUT from 63 to 66 MiB/s here; with drives on separate devices it should matter more, but that was not measured. GET of whole objects reads only the data shards, which were in the page cache, so that number mostly measures copying.

## Testing

```sh
gofmt -l . && go vet ./...
go test ./...                     # unit, property, model and HTTP tests
go test -race -short ./...
./scripts/fuzz.sh 20s             # xl.meta, S3 XML, Authorization, Range, codec, aws-chunked
./scripts/mutants.sh              # planted bugs must make tests fail
./scripts/interop.sh              # curl --aws-sigv4 against a real server on 127.0.0.1
cd e2e && npm install && npx playwright test   # after ./scripts/build-web.sh
```

What the tests check:

- **Reed-Solomon properties.** For 400 random shapes (k up to 16, m up to 8, and some with more than 200 data shards), random data and random erasures of up to m shards: parity equals a slow textbook implementation byte for byte, and reconstruction returns the original shards. Every erasure pattern is tried for 4+2, 3+3, 6+3 and 5+4. More than m erasures return an error and leave the shards alone. All 65,536 field products are checked against shift-and-add multiplication.
- **Model-based store test.** 40 runs of 400 random operations (PUT, GET, DELETE, heal) against the store and a map, over random shapes and drive counts, with faults injected into at most m drives per epoch: offline, replaced by an empty drive, out of space, torn writes, bit flips. Every read must return exactly the last acknowledged value, so both an error and wrong data fail the test; failed writes may or may not have happened. After each epoch everything is repaired and deep-healed, an independent checker verifies every shard file and xl.meta copy, and m random drives are taken offline for another full read. Across the 40 runs: 4,632 PUTs (163 refused for lack of quorum), 3,986 GETs, 826 DELETEs, 566 injected faults over 370 epochs, and 1,306 shards rebuilt by healing.
- **Beyond the budget.** With m+1 drives gone, reads fail with a quorum error and writes are refused without changing the object. With m+1 copies wiped from drives that still answer, GET, HEAD and listing report the object as unreadable (503, and a count header on the listing), never as missing, and healing leaves the remains alone.
- **Crash points.** The store is stopped after each of the 109 file-system changes of an overwrite, the 61 of a delete and the 235 of a multipart upload and completion, then restarted on the same drives: the key must read as the old or the new value and be fully redundant after a deep heal.
- **Consistency edges.** An overwrite stamped by a clock set back an hour still wins; a bucket deleted while a PUT is in flight does not come back; deleting a bucket with drives offline is refused; a multipart completion that misses the write quorum can be retried; abort leaves no files; reading a 100-part object never has more than k+m shard files open.
- **Hostile input.** Keys such as `../x`, `/abs`, `a\0b`, `..\..\x` and keys differing only in case, stored on real directories: each reads back its own value and nothing is written outside its bucket directory. Bodies without a Content-Length are cut off at the size limit; 1,100-byte keys, bad `max-keys`, deeply nested or entity-laden or 10,001-part CompleteMultipartUpload bodies are refused quickly.
- **S3 over HTTP.** Go's `net/http` client against the handler on 127.0.0.1: object lifecycle, user metadata, five range forms and an unsatisfiable range, eleven combinations of conditional headers including their precedence, Content-MD5 and signed-hash mismatches (nothing stored), wrong secret, clock skew, presigned URLs, paging ListObjectsV2 with a delimiter, multipart with the `-N` ETag, and degraded reads with drives offline. Listing is also compared with a direct model over 300 random prefix, delimiter and page-size combinations.
- **SigV4 known answers.** The signing-key example, the `get-vanilla` test-suite case, the four S3 Authorization-header examples and the S3 presigned-URL example from the AWS documentation, typed in by hand.
- **Streaming uploads.** The chunked-upload example from the AWS documentation (seed signature, the three chunk signatures, the 66,824-byte encoded length) is typed in and checked. Each streaming variant is sent over HTTP as a valid body and as a truncated one, with too small and too large a declared decoded length, with garbage framing, an altered chunk, a wrong trailing checksum and a wrong trailer signature; every bad one is refused and nothing is stored. Also: streaming parts, header checksums, unknown algorithms, the size limit on the decoded stream, chunks under 8 KiB followed by more data, and `If-None-Match: *`. Outside the suite, boto3 (with its TLS check patched out so it sends aws-chunked over plain HTTP) uploaded objects and parts with trailing CRC32, SHA-1 and SHA-256 checksums.
- **SigV4 edges.** Skew of 14 minutes either way passes and 16 fails; presigned URLs of exactly 7 days pass, longer ones and ones dated in the future fail; header values are trimmed and collapsed only in the canonical form (stored metadata keeps its spaces); the path is encoded once; an `x-amz-*` header added after signing is refused; signed payload hashes are checked on parts and on the completion body; `UNSIGNED-PAYLOAD` is accepted.
- **Interop.** curl's own SigV4 signer creates a bucket, uploads 300 KB, reads it whole and by range, lists, fetches a presigned URL, and stores a key that needs percent-encoding with an `x-amz-meta-*` header curl signs (the value, with a double space, must come back unchanged). If the aws CLI is installed (it is on GitHub's Ubuntu runners), the script also runs `aws s3 cp` up and down with a 12 MB file (multipart) and a small one, `aws s3 ls`, and `aws s3api put-object --checksum-algorithm CRC32`; locally it passed with aws CLI v1 (botocore), which over plain HTTP signs the payload hash and sends the checksum as a header rather than streaming. rclone runs if installed; it was not, so that path is untested.
- **Fuzzing.** The xl.meta decoder (anything accepted re-encodes to the same bytes), the CompleteMultipartUpload XML parser, the Authorization header parser, the Range parser, the codec, and the aws-chunked decoder (anything accepted has the declared length).
- **Planted bugs.** 7 of 7 caught: GF exponent table off by one, reconstruction using shard positions instead of shard indexes, SigV4 canonical query not sorted, healing skipping bit-rot checks, write quorum k instead of k+1, shard checksums ignored on read, multipart ETag computed as the MD5 of the whole object.
- **Browser.** Playwright at 375 and 1024 pixels with Verdana forced: no sideways overflow, no clipped controls, both canvases drawn; knocking out m drives still reads, one more fails cleanly, and replacing a drive plus flipping a bit is repaired by the scrubber.

## Limitations

- Single node and single process. Locks are in memory; two servers on the same drives would corrupt each other.
- The drive set is fixed. The ring would place objects differently after adding a drive, and there is no rebalancing, so existing objects would become unreadable.
- One key pair, no IAM, no bucket policies, no ACLs, no TLS. Bucket creation times are not recorded.
- Not implemented: object versioning in the API, CopyObject, multi-object delete, ListObjects v1, ListParts and ListMultipartUploads, streaming SigV4a (ECDSA) payloads, virtual-host-style URLs, multiple ranges, server-side encryption, lifecycle rules.
- Keys are limited to 255 bytes after escaping (S3 allows 1,024); upper-case letters and bytes outside `[a-z0-9-_.~]` take three bytes each.
- Listing reads xl.meta for every key it returns and walks every key in the bucket, so it gets slow with many objects. Damaged objects (fewer than k copies left) are left out of listings and only counted in an `X-Gristmill-Unreadable-Keys` header; if drives are silent the listing fails with 503 instead.
- A damaged object stays damaged: healing does not delete it, and GET answers 503 until a DELETE or PUT of the key replaces it.
- Deleting a bucket needs every drive online, and waits for object writes in flight (they hold a store-wide shared lock, so a long PUT delays it and everything queued behind it).
- A write that fails part way is rolled back on the drives that committed it; if the rollback fails too, the write may become visible later. The error tells the client only that it was not acknowledged.
- Reads of objects with more than 32 parts open each part's files as they reach it, so overwriting such an object while it is being read can make that read fail.
- Crash safety relies on rename and directory sync semantics (POSIX `fsync`; `F_FULLFSYNC` on macOS). The crash-point test stops the process at every step but runs on in-memory drives, which do not lose unsynced data.
- Checksums (`x-amz-checksum-*`) are verified on upload and echoed in the PUT response, but not stored: GET does not return them, and the per-part checksums in CompleteMultipartUpload are ignored. The signed-trailer string to sign follows the AWS description but has no documented example to check against; only the plain signed-chunk variant is checked against AWS's numbers.
- The codec has no SIMD. Throughput is measured on one old machine.

## Licence

MIT. See [LICENSE](LICENSE).
