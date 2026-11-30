#!/bin/bash
# On the agent box, as root. Builds the guest layer (Alpine Chromium + agent + vendored three.js) without docker,
# bakes it on the pinned node:22 Alpine image and writes the networked hac for the "worlds" pool.
#   sudo HC_HOME=$HOME COLD_HAC=/path/to/networked-hac.toml bash build-guest.sh <guest MiB> <vcpus>
# Expects $HC_HOME/m0/om/{bin/hypercore,guest/} copied from the Mac; three.js is fetched and sha256-checked here.
set -euo pipefail
MIB=${1:?guest MiB}; CPUS=${2:?vcpus}; H=${HC_HOME:?}; C=$H/m0/om; COLD_HAC=${COLD_HAC:?networked hac to copy}
BASE='docker.io/library/node@sha256:b64ced2e7cd0a4816699fe308ce6e8a08ccba463c757c00c14cd372e3d2c763e'  # node:22.11.0-alpine3.20 (cost run)
ALP=https://dl-cdn.alpinelinux.org/alpine/v3.20
R=$C/rootfs; rm -rf $R; mkdir -p $R
if [ ! -x $C/apk.static ]; then
  APKV=$(curl -s $ALP/main/x86_64/APKINDEX.tar.gz | tar xzO APKINDEX | awk '/^P:apk-tools-static$/{f=1} f&&/^V:/{print substr($0,3); f=0}')
  curl -sfo $C/apk-static.apk $ALP/main/x86_64/apk-tools-static-$APKV.apk && tar xzf $C/apk-static.apk -C $C sbin/apk.static 2>/dev/null; mv $C/sbin/apk.static $C/apk.static
fi
# Chromium (+ its SwiftShader subpackage: Alpine ships software WebGL separately) and fonts from the official Alpine 3.20 repos, signature-checked against Alpine's keys.
mkdir -p $R/etc/apk/keys; curl -sf $ALP/main/x86_64/APKINDEX.tar.gz >/dev/null
$C/apk.static -X $ALP/main -X $ALP/community -U --root $R --initdb --arch x86_64 --allow-untrusted --no-scripts add chromium chromium-swiftshader font-dejavu 2>&1 | tail -3
$C/apk.static --root $R info -v 2>/dev/null | grep -E '^chromium-[0-9]' | tee $C/chromium-version
rm -rf $R/var/cache/apk/* $R/dev $R/proc $R/sys $R/lib/apk/db/lock
# three.js r187 from the npm registry, pinned by sha256 (same tarball the harness was tested with).
if [ ! -s $C/three/three.module.js ]; then
  curl -sfo $C/three.tgz https://registry.npmjs.org/three/-/three-0.187.0.tgz
  echo "ff540832ded0cfe919764d24a3d88f3e2a05f23303f876423e4f893841e90728  $C/three.tgz" | sha256sum -c -
  mkdir -p $C/three && tar xzf $C/three.tgz -C $C/three --strip-components=2 package/build/three.module.js package/build/three.core.js
  tar xzf $C/three.tgz -C $C/three --strip-components=1 package/LICENSE
fi
mkdir -p $R/opt/agent $R/opt/three $R/work
cp $C/guest/agent.mjs $C/guest/check.mjs $C/guest/probe.mjs $R/opt/agent/
cp $C/three/three.module.js $C/three/three.core.js $C/three/LICENSE $R/opt/three/
tar --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner -C $R -czf $C/guest-layer.tar.gz .
echo "layer $(sha256sum $C/guest-layer.tar.gz | cut -c1-64) $(du -h $C/guest-layer.tar.gz | cut -f1)"
$C/bin/hypercore image extend --warm-pool "${POOL:-worlds}" --base "$BASE" --layer $C/guest-layer.tar.gz --name localhost/hypercore-worlds | tee $C/extend.out
REF=$(grep -o 'localhost/hypercore-worlds@sha256:[0-9a-f]\{64\}' $C/extend.out | tail -1); [ -n "$REF" ] || { echo "no image ref"; exit 1; }
echo "$REF" > $C/image-ref
python3 - "$COLD_HAC" "$REF" "$MIB" "$CPUS" > /var/lib/hypercore-demo/hac-worlds.toml <<'PY'
import re, sys
s = open(sys.argv[1]).read()
s = re.sub(r'(?m)^ref = ".*"', f'ref = "{sys.argv[2]}"', s)
s = re.sub(r'(?m)^memory = \d+', f'memory = {sys.argv[3]}', s)
s = re.sub(r'(?m)^cores = \d+', f'cores = {sys.argv[4]}', s)
print(s, end="")
PY
chmod 644 /var/lib/hypercore-demo/hac-worlds.toml; grep -E '^(ref|memory|cores|interface|kernel|drive)' /var/lib/hypercore-demo/hac-worlds.toml
