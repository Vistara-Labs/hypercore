#!/usr/bin/env bash
# Build the test suite baked into the demo workload image: Go standard-library test binaries from the pinned toolchain.
# Each candidate package is compiled as a static, stripped test binary, then run once in a
# guest-like sandbox (empty working dir, no GOROOT, no network, unprivileged). Only packages
# whose binary passes there are kept, so the suite needs nothing a BusyBox guest lacks.
#   build_suite.sh OUT_DIR [GO_BIN]
set -euo pipefail
out=${1:?out dir}; go=${2:-go}
mkdir -p "$out/bin" "$out/sandbox-logs"
pkgs=(
  bufio bytes strings strconv unicode unicode/utf8 unicode/utf16 sort slices maps container/heap container/list container/ring
  fmt errors math math/big math/bits math/cmplx math/rand math/rand/v2
  regexp regexp/syntax text/template text/template/parse text/tabwriter text/scanner html html/template
  encoding/json encoding/base64 encoding/base32 encoding/hex encoding/binary encoding/gob encoding/xml encoding/csv encoding/asn1 encoding/pem
  compress/flate compress/gzip compress/zlib compress/lzw compress/bzip2 hash/crc32 hash/crc64 hash/adler32 hash/fnv hash/maphash
  crypto/sha1 crypto/sha256 crypto/sha512 crypto/md5 crypto/hmac crypto/aes crypto/cipher crypto/des crypto/rc4 crypto/subtle
  crypto/ecdh crypto/ecdsa crypto/ed25519 crypto/elliptic crypto/rsa crypto/hkdf crypto/pbkdf2 crypto/sha3 crypto/mlkem
  image image/color image/draw image/png image/jpeg image/gif
  go/scanner go/token go/ast go/parser go/printer go/format go/constant go/doc/comment
  path path/filepath io io/fs bytes net/url net/netip mime mime/quotedprintable index/suffixarray
  sync sync/atomic context unique iter strings
)
export CGO_ENABLED=0 GOFLAGS=-mod=mod
: > "$out/suite.tsv"
for p in $(printf '%s\n' "${pkgs[@]}" | awk '!seen[$0]++'); do
  b="$out/bin/$(echo "$p" | tr / _).test"
  if ! "$go" test -c -o "$b" -ldflags='-s -w' "$p" >/dev/null 2>&1 || [ ! -x "$b" ]; then echo "skip $p: no test binary"; rm -f "$b"; continue; fi
  sb=$(mktemp -d); cp "$b" "$sb/t"; chmod 755 "$sb" "$sb/t"
  t0=$(date +%s.%N)
  if sudo unshare -n setpriv --reuid=nobody --regid=nogroup --clear-groups env -i HOME=/tmp PATH=/usr/bin:/bin \
       sh -c "cd $sb && ./t -test.count=1" >"$out/sandbox-logs/$(basename "$b").log" 2>&1; then
    t1=$(date +%s.%N); n=$("$b" -test.list '.*' | grep -c '^Test' || true)
    printf '%s\t%s\t%s\t%s\n' "$p" "$(basename "$b")" "$n" "$(echo "$t1 - $t0" | bc)" >> "$out/suite.tsv"
    echo "keep $p ($n tests, $(echo "$t1 - $t0" | bc | cut -c1-5)s)"
  else
    echo "drop $p: fails in guest-like sandbox"; rm -f "$b"
  fi
  rm -rf "$sb"
done
"$go" version > "$out/toolchain.txt"
awk -F'\t' '{n+=$3; s+=$4} END {printf "suite: %d packages, %d tests, %.1fs in sandbox\n", NR, n, s}' "$out/suite.tsv"
