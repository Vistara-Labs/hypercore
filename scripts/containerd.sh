#!/bin/bash

set -euo pipefail

export PATH="/opt/hypercore/bin:$PATH"

HYPERCORE_BASE="/var/lib/hypercore"

CONTAINERD_ROOT="$HYPERCORE_BASE/containerd"
CONTAINERD_SOCK="$HYPERCORE_BASE/containerd.sock"

# State is ephemeral
CONTAINERD_STATE="/run/hypercore/containerd"

POOL_NAME="hypercore-dev-thinpool"
DEVMAPPER_ROOT_PATH="$HYPERCORE_BASE/devmapper"
DATA_BYTES="${HYPERCORE_DEVMAPPER_DATA_BYTES:-536870912}"

if [[ ! "$DATA_BYTES" =~ ^[0-9]+$ ]] || (( DATA_BYTES < 536870912 )); then
	echo "HYPERCORE_DEVMAPPER_DATA_BYTES must be an integer of at least 536870912" >&2
	exit 2
fi

mkdir -p "$DEVMAPPER_ROOT_PATH"

DATA_FILE="$DEVMAPPER_ROOT_PATH/data"
if [ ! -f "$DATA_FILE" ]; then
	: >"$DATA_FILE"
fi
EXISTING_DATA_BYTES="$(stat -c '%s' "$DATA_FILE")"
if (( EXISTING_DATA_BYTES < DATA_BYTES )); then
	if dmsetup info "$POOL_NAME" >/dev/null 2>&1; then
		echo "Cannot grow $DATA_FILE while $POOL_NAME is active; stop containerd and guests first" >&2
		exit 1
	fi
	truncate -s "$DATA_BYTES" "$DATA_FILE"
fi

if [ ! -f "$DEVMAPPER_ROOT_PATH/metadata" ]; then
	: >"$DEVMAPPER_ROOT_PATH/metadata"
	truncate -s 1G "$DEVMAPPER_ROOT_PATH/metadata"
fi

find_dev() {
	_dev="$(losetup --output NAME --noheadings --associated "$1")"
	if [ -z "$_dev" ]; then
		_dev="$(losetup --find --show "$1")"
	fi
	echo "$_dev"
}

DATADEV="$(find_dev "$DATA_FILE")"
METADEV="$(find_dev "$DEVMAPPER_ROOT_PATH/metadata")"
if (( $(blockdev --getsize64 -q "$DATADEV") < DATA_BYTES )); then
	losetup --set-capacity "$DATADEV"
fi

SECTORSIZE=512
DATASIZE="$(blockdev --getsize64 -q "$DATADEV")"
LENGTH_SECTORS="$(echo "$DATASIZE/$SECTORSIZE" | bc)"
DATA_BLOCK_SIZE=128
LOW_WATER_MARK=32768
THINP_TABLE="0 $LENGTH_SECTORS thin-pool $METADEV $DATADEV $DATA_BLOCK_SIZE $LOW_WATER_MARK 1 skip_block_zeroing"

dmsetup reload "$POOL_NAME" --table "$THINP_TABLE" ||
	dmsetup create "$POOL_NAME" --table "$THINP_TABLE"

exec containerd --root "$CONTAINERD_ROOT" --state "$CONTAINERD_STATE" --config /dev/stdin <<EOF
version = 2

[grpc]
address = "$CONTAINERD_SOCK"

[plugins]
  [plugins.'io.containerd.snapshotter.v1.devmapper']
    pool_name = "$POOL_NAME"
    base_image_size = "512MB"
    root_path = "$DEVMAPPER_ROOT_PATH"
EOF
