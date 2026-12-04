#!/bin/sh
# Runs every fuzz target for the given time each (default 10s).
set -eu
cd "$(dirname "$0")/.."
t="${1:-10s}"
go test -run XXX -fuzz '^FuzzDecodeMeta$' -fuzztime "$t" ./store
go test -run XXX -fuzz '^FuzzParseComplete$' -fuzztime "$t" ./s3
go test -run XXX -fuzz '^FuzzParseAuthorization$' -fuzztime "$t" ./s3
go test -run XXX -fuzz '^FuzzParseRange$' -fuzztime "$t" ./s3
go test -run XXX -fuzz '^FuzzReconstruct$' -fuzztime "$t" ./rs
go test -run XXX -fuzz '^FuzzChunked$' -fuzztime "$t" ./s3
